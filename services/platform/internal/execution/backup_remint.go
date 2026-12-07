package execution

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/astilbahq/astilba/services/platform/internal/sweep"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// A renewed server's managed destination lost its key with the revocation, and a rotation replaces
// a key the server still holds, because the owner asked or its account's key_rotation_days says
// so. The re-mint gives it a new one through the same two transactions as a new destination, then
// moves each of its policies to a new generation and installs it, since an agent ignores an install
// of the generation it has. The policies keep their repositories and sealed passwords. A rotated
// key stays active until the server reports those generations, and the sweep then supersedes and
// revokes it. See docs/backups.md#managed-keys.
type remintArgs struct {
	Workspace   uuid.UUID `json:"workspace"`
	Destination uuid.UUID `json:"destination"`
}

func (remintArgs) Kind() string { return "platform_backup_remint_v1" }

func (a remintArgs) requestSubject() string { return a.Destination.String() }

// remintOpts queues at most one re-mint of a destination that hasn't finished. A claim made while
// one runs, such as after the owner's retry, is taken for that one, which runs again once it has
// finished (see requestJob).
var remintOpts = river.InsertOpts{MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: requestedStates}}

type remintWorker struct {
	river.WorkerDefaults[remintArgs]
	service *Service
}

// A mint waits through IAM's propagation delay, up to its key's mint deadline, which is longer than
// River leaves other jobs before rescuing them (see jobDeadline).
func (w *remintWorker) Timeout(*river.Job[remintArgs]) time.Duration {
	return rescuedAfter(w.budget())
}

const (
	// remintStarting is how long after River fetches a re-mint it may record its new key.
	remintStarting = time.Minute
	// remintRecording is what a re-mint has, after its key's mint deadline, to record what the mint
	// made.
	remintRecording = time.Minute
)

// budget is the time to record the new key, the mint deadline counted from then, and the time to
// record what the mint made.
func (*remintWorker) budget() time.Duration { return remintStarting + mintDeadline + remintRecording }

var remintPrincipal = secretbroker.System("backup-remint")

func (w *remintWorker) Work(ctx context.Context, job *river.Job[remintArgs]) error {
	return runRequested(ctx, w.service, job, &remintOpts, func(ctx context.Context) error {
		return w.service.remint(ctx, job.Args.Workspace, job.Args.Destination)
	})
}

// remint gives the destination the new key it needs, if it still needs one, or records why it
// couldn't.
func (s *Service) remint(ctx context.Context, ws, destination uuid.UUID) error {
	start, cancel := remintStart(ctx)
	key, err := s.startRemint(start, ws, destination)
	cancel()
	if errors.Is(err, errNoRemint) {
		// A failure recorded while it needed one no longer stands.
		return s.Store.WorkspaceWriteTransaction(ctx, ws, func(tx pgx.Tx) error {
			return db.New(tx).RecordBackupRemint(ctx, db.RecordBackupRemintParams{WorkspaceID: ws, ID: destination})
		})
	} else if err != nil {
		return s.remintFailed(ctx, ws, destination, err)
	}
	// Once the key is recorded, the job finishes it even if River stops the job: the key is either
	// activated or latched, never left minting, unless the job reaches its hard deadline, as a
	// process killed then would have, when the key sweep latches it once its mint deadline passes.
	work, cancel := detached(ctx)
	defer cancel()
	m, err := s.mintKey(work, remintPrincipal, ws, key)
	defer m.clear()
	if err == nil {
		err = s.finishRemint(work, ws, destination, m)
	}
	if err != nil {
		if latch := s.latchKey(work, ws, key, err); latch != nil {
			return latch
		}
		return s.remintFailed(work, ws, destination, err)
	}
	return s.Store.WorkspaceWriteTransaction(work, ws, func(tx pgx.Tx) error {
		return db.New(tx).RecordBackupRemint(work, db.RecordBackupRemintParams{WorkspaceID: ws, ID: destination})
	})
}

var errNoRemint = errors.New("the destination doesn't need a new key")

// keyNeed is why a managed destination needs a new key, by ClaimTurnRemint's rule: none once
// a mint is under way or while two keys are active, a re-mint once a key it had is gone, and a
// rotation of its one active key when the owner asked or it is due.
func keyNeed(k db.BackupDestinationKeyStateRow) error {
	switch {
	case k.Activated == 0 || k.Minting > 0:
		return errNoRemint
	case k.Active == 0, k.Active == 1 && (k.Requested || k.Due):
		return nil
	}
	return errNoRemint
}

// remintFailed records why the destination still has no new key. While its server is revoked, no
// key is made for it until it is renewed, and the revocation cleared the destination's failures,
// so the failure is cleared rather than recorded. One revoked and renewed during the attempt is
// recorded as failed, and its next attempt makes the renewed server's key.
func (s *Service) remintFailed(ctx context.Context, ws, destination uuid.UUID, cause error) error {
	work, cancel := detached(ctx)
	defer cancel()
	return s.Store.WorkspaceWriteTransaction(work, ws, func(tx pgx.Tx) error {
		q := db.New(tx)
		d, err := q.ManagedBackupDestination(work, db.ManagedBackupDestinationParams{WorkspaceID: ws, ID: destination})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if d.ServerID != nil {
			if revoked, err := serverRevoked(work, tx, ws, *d.ServerID); err != nil {
				return err
			} else if revoked {
				return q.RecordBackupRemint(work, db.RecordBackupRemintParams{WorkspaceID: ws, ID: destination})
			}
		}
		return q.RecordBackupRemintFailure(work, db.RecordBackupRemintFailureParams{WorkspaceID: ws, ID: destination, RemintError: fixedText(errorCode(cause))})
	})
}

// remintStart is ctx ending once a key recorded as minting could no longer reach its mint deadline,
// and have what the mint made recorded, by ctx's deadline. The mint deadline is counted from when
// the key is recorded, and a wait for the workspace's turn mustn't cut the mint short and leave no
// time to record why it failed.
func remintStart(ctx context.Context) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, end.Add(-(mintDeadline + remintRecording)))
	}
	return context.WithCancel(ctx)
}

// startRemint records the new key as minting, in the workspace's turn, once the destination still
// needs one: its server isn't revoked and keyNeed says so.
func (s *Service) startRemint(ctx context.Context, ws, destination uuid.UUID) (uuid.UUID, error) {
	key := uuid.New()
	err := s.Store.WorkspaceWriteTransaction(ctx, ws, func(tx pgx.Tx) error {
		q := db.New(tx)
		d, err := q.ManagedBackupDestination(ctx, db.ManagedBackupDestinationParams{WorkspaceID: ws, ID: destination})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoRemint
		} else if err != nil {
			return err
		}
		if d.ServerID == nil || d.AccountID == nil {
			return errNoRemint
		}
		if revoked, err := serverRevoked(ctx, tx, ws, *d.ServerID); err != nil {
			return err
		} else if revoked {
			return errNoRemint
		}
		state, err := q.BackupDestinationKeyState(ctx, db.BackupDestinationKeyStateParams{WorkspaceID: ws, ID: destination})
		if err != nil {
			return err
		}
		if err = keyNeed(state); err != nil {
			return err
		}
		var config backup.Destination
		if err = json.Unmarshal(d.Configuration, &config); err != nil {
			return err
		}
		scope := config.KeyScope(ws)
		return q.InsertBackupStorageKey(ctx, db.InsertBackupStorageKeyParams{ID: key, WorkspaceID: ws, AccountID: *d.AccountID, DestinationID: &destination, HolderServerID: d.ServerID, Purpose: "server", Scope: fixedText(scope), UserName: keyUserName(key)})
	})
	if errors.Is(err, errNoRemint) {
		return uuid.Nil, errNoRemint
	}
	return key, err
}

// finishRemint activates the new key and moves each of the destination's policies past the
// generation its server has, recording those generations on the key. A re-mint's old key was
// latched when its server was revoked. A rotation's is still active, and the generations let the
// sweep supersede it once the server has installed the new key, as they do where a management
// recovery merged two histories that each re-minted. Management queues the installs itself (see
// queueKeyInstalls), so a coordinated schedule, which runs only at its installed generation,
// never stops waiting for the owner.
func (s *Service) finishRemint(ctx context.Context, ws, destination uuid.UUID, m minted) error {
	session, err := s.activation(ctx, remintPrincipal, ws, m.key)
	if err != nil {
		return err
	}
	err = s.Store.WorkspaceWriteTransaction(ctx, ws, func(tx pgx.Tx) error {
		q := db.New(tx)
		rows, err := q.DestinationPolicyGenerations(ctx, db.DestinationPolicyGenerationsParams{WorkspaceID: ws, DestinationID: destination.String()})
		if err != nil {
			return err
		}
		installs := make([]keyInstall, 0, len(rows))
		for _, row := range rows {
			var p backup.Policy
			if err = json.Unmarshal(row.Configuration, &p); err != nil {
				return err
			}
			// A restore can leave the configuration behind what the agent has, so the new
			// generation is past both.
			p.Generation = max(p.Generation, row.Reported) + 1
			raw, err := stablejson.Marshal(p)
			if err != nil {
				return err
			}
			if err = q.UpdateBackupPolicyConfiguration(ctx, db.UpdateBackupPolicyConfigurationParams{WorkspaceID: ws, ID: row.ID, Configuration: raw}); err != nil {
				return err
			}
			installs = append(installs, keyInstall{Policy: row.ID, Generation: p.Generation})
		}
		ok, err := s.activateKey(ctx, tx, session, ws, m, installs, nil)
		if err != nil {
			return err
		}
		if !ok {
			return errKeyNotMinting
		}
		return nil
	})
	session.Close(ctx, secretbroker.UsedIf(err == nil))
	return err
}

// installRequestKey is the request key of management's attempt to install a policy generation
// for a key, so a pass that replays an attempt never queues a second one.
func installRequestKey(key, policy uuid.UUID, generation int64, attempt int32) uuid.UUID {
	raw, _ := stablejson.Marshal(struct {
		keyInstall
		Attempt int32 `json:"attempt"`
	}{keyInstall{Policy: policy, Generation: generation}, attempt})
	return uuid.NewSHA1(key, raw)
}

// Installs are database work that takes milliseconds apiece. They come before revocation, which
// waits on AWS, and may use keyInstallBudget of the key sweep's pass, and each workspace
// keyInstallShare of that, so revocation keeps the rest of the pass and each pass gives at least
// keyInstallBudget/keyInstallShare (3) workspaces a turn.
const (
	keyInstallBudget = 1200 * time.Millisecond
	keyInstallShare  = 400 * time.Millisecond
)

// queueKeyInstalls queues the installs re-mints are waiting for, a key at a time, until no key's
// are due or its part of the pass ends. An environment runs one operation at a time, so an
// install that can't start now is tried again a minute on. One that ended without its server
// reporting the generation, for example because the agent was offline until the command expired,
// is tried again under the key's next attempt, backing off. The claim takes the workspace whose
// turn is readiest, so each workspace with a key due has one looked at before any has a second,
// and a workspace waits for at most the passes the workspaces ahead of it take a turn each in. One
// whose keys have used its share, or whose turn found no key it could take, sits out the rest of
// the pass.
func (s *Service) queueKeyInstalls(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, keyInstallBudget)
	defer cancel()
	spent := map[uuid.UUID]time.Duration{}
	stalled := []uuid.UUID{}
	for {
		ws, key, err := s.claimKeyInstall(ctx, stalled)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if ws == uuid.Nil {
			return nil
		}
		if key == nil {
			stalled = append(stalled, ws)
			continue
		}
		began := time.Now()
		_ = sweep.Item(ctx, "backup_key_install", ws, keyInstallShare-spent[ws], func(item context.Context) error {
			return s.queueKeyInstall(item, ws, *key)
		})
		spent[ws] += time.Since(began)
		if spent[ws] >= keyInstallShare {
			stalled = append(stalled, ws)
		}
	}
}

// claimKeyInstall takes the readiest workspace's turn and claims its key whose installs have been
// due longest, in two statements of one transaction: the claim reads the workspace's keys after
// its turn is held, so a write that brings a key due either committed before and is seen, or waits
// for the turn and brings it forward after the claim has moved it on (TakeKeyInstallTurn). The
// workspace is uuid.Nil when no turn is ready, and the key nil when the turn found none to take.
func (s *Service) claimKeyInstall(ctx context.Context, stalled []uuid.UUID) (ws uuid.UUID, key *uuid.UUID, err error) {
	err = s.Store.Transaction(ctx, func(q *db.Queries) error {
		taken, err := q.TakeKeyInstallTurn(ctx, stalled)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if key, err = q.ClaimTurnKeyInstall(ctx, taken); err != nil {
			return err
		}
		ws = taken
		return nil
	})
	if err != nil {
		return uuid.Nil, nil, err
	}
	return ws, key, nil
}

// queueKeyInstall queues one key's pending installs and records when to look at them again.
// Each install is queued in a transaction of its own, so the installs queued before the key's
// share of the pass runs out stay queued, and the next pass, which reads them back as queued, goes
// on from there: a destination with more policies than one share can install still installs them
// all. An install queues the policy as its transaction reads it, so one saved since the read is
// installed as saved, which that save installs anyway. An install refused for now, such as one
// whose environment or server is busy, leaves the others standing. A busy environment or server
// is refused only by the active-operation indexes, which raise a unique violation that
// store.Normalize reports as a conflict.
func (s *Service) queueKeyInstall(ctx context.Context, ws, key uuid.UUID) error {
	q := s.Store.Queries
	rows, err := q.KeyPendingInstalls(ctx, db.KeyPendingInstallsParams{WorkspaceID: ws, ID: key})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return q.RestKeyInstalls(ctx, db.RestKeyInstallsParams{WorkspaceID: ws, ID: key})
	}
	requests := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		requests[i] = installRequestKey(key, row.PolicyID, row.Generation, row.InstallAttempts)
	}
	queued, err := q.InstallOperationStates(ctx, db.InstallOperationStatesParams{WorkspaceID: ws, RequestKeys: requests})
	if err != nil {
		return err
	}
	states := make(map[uuid.UUID]string, len(queued))
	for _, op := range queued {
		states[op.RequestKey] = op.State
	}
	retry := false
	for i, row := range rows {
		switch state, ok := states[requests[i]]; {
		case !ok:
			err = s.Store.WorkspaceWriteTransaction(ctx, ws, func(tx pgx.Tx) error {
				_, err := s.backupCommand(ctx, tx, ws, row.EnvironmentID, row.PolicyID, api.BackupCommandRequest{Action: "install", RequestKey: requests[i]})
				return err
			})
			if _, refused := errors.AsType[*domain.Error](err); err != nil && !refused {
				return err
			}
		case state == "failed" || state == "cancelled":
			retry = true
		}
	}
	return q.RecordKeyInstallPass(ctx, db.RecordKeyInstallPassParams{WorkspaceID: ws, ID: key, Retry: retry})
}
