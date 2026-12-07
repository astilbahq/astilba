package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/diagnostic"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/astilbahq/astilba/services/platform/internal/sweep"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// The key sweep drives every minted key to the state its rows ask for. Revocation is desired
// state, not an event: a key is latched (revoking) when its holder is revoked, its recovery has
// ended, its mint failed or never finished, or a newer key has replaced it on a server that
// installed that one, and
// the sweep revokes latched keys at AWS until AWS confirms. It also starts re-mints for renewed
// servers' destinations and rotations of keys that are due. See docs/backups.md#managed-keys.
type keySweepWorker struct {
	river.WorkerDefaults[keySweepArgs]
	service *Service
}

func (w *keySweepWorker) Work(ctx context.Context, job *river.Job[keySweepArgs]) error {
	return runRequested(ctx, w.service, job, &keySweepNow, w.service.runKeySweep)
}

// keySweepPrincipal opens admin credentials for revocation, whatever the workspace's
// subscription state: revocation only takes access away.
var keySweepPrincipal = secretbroker.System("backup-keys")

func (s *Service) runKeySweep(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sweepPassBudget)
	defer cancel()
	// Each step runs whatever an earlier one hit, so nothing stops revocation. Latching runs
	// first, so the keys it latches are revoked in the same pass. Latching, re-mints and installs
	// each have a bounded part of the pass, so revocation, which takes the rest, keeps at least
	// sweepPassBudget less those parts, however many keys an import gave a workspace, and all the
	// time they leave unused. Installs come before revocation so it can't hold them up while the
	// rotations they finish keep old keys active.
	// Each part's deadline starts when the part does, so one can't spend the next one's time.
	latched := s.latchDerivedKeys(ctx)
	remints, cancelRemints := context.WithTimeout(ctx, keyRemintBudget)
	reminted := s.queueRemints(remints)
	if remints.Err() != nil {
		// Re-mints cut short by their part of the pass go on in the next; that isn't a failure.
		reminted = nil
	}
	cancelRemints()
	return errors.Join(latched, reminted, s.queueKeyInstalls(ctx), s.RevokeDueKeys(ctx))
}

// Latching and re-mints are database work that takes milliseconds apiece; a workspace's share of
// either bounds how long its own held lock can cost the pass. Latching may use keyLatchBudget of
// the key sweep's pass, and each workspace keyLatchShare of that, so each pass gives at least
// keyLatchBudget/keyLatchShare (3) workspaces a turn; re-mint claims may use keyRemintBudget, and
// each workspace keyRemintShare of that (4 a pass). Latching may overrun its part by one share to
// record a turn's progress. With keyInstallBudget, revocation keeps at least KeyRevocationLeast
// (4.4 s) of each pass, the part AWS's answers take. A workspace's revocations may use
// keyRevocationShare of it, and a key is claimed only with keyRevocationAsk left to ask AWS and
// keyRevocationRecord more to record the answer, so even when the workspace whose turn comes first
// takes its whole share, as one whose AWS account answers slowly can, the next still has a
// revocation's time, with keyRevocationSlack over for the milliseconds between parts.
const (
	keyLatchBudget     = 1200 * time.Millisecond
	keyLatchShare      = 400 * time.Millisecond
	keyRemintBudget    = 800 * time.Millisecond
	keyRemintShare     = 200 * time.Millisecond
	keyRevocationSlack = 250 * time.Millisecond
)

// KeyRevocationLeast is the least of each key sweep pass that revocation keeps, when latching,
// with its overrun, re-mints and installs take all their parts.
const KeyRevocationLeast = sweepPassBudget - keyLatchBudget - keyLatchShare - keyRemintBudget - keyInstallBudget

// The conversion refuses to compile if revocation keeps less than one workspace's share, another's
// time to ask AWS and record the answer, and the slack.
const _ = uint64(KeyRevocationLeast - keyRevocationShare - keyRevocationAsk - keyRevocationRecord - keyRevocationSlack)

// latchDerivedKeys latches the keys whose rows say they are done with: keys still minting past
// their deadline, recovery keys whose operation has ended however it ended, and server keys
// replaced by a newer one that their holder has installed (see LatchSupersededDestinationKeys). A
// rotation leaves two active server keys until then, as does a management recovery that merges
// two histories, each of which re-minted the destination. Each part runs whatever an earlier one
// hit, and one cut short because latching's part of the pass ended is not a failure.
func (s *Service) latchDerivedKeys(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, keyLatchBudget)
	defer cancel()
	failed := func(err error) error {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	_, minting := s.Store.Queries.LatchExpiredMintingKeys(ctx)
	minting = failed(minting)
	_, recovery := s.Store.Queries.LatchEndedRecoveryKeys(ctx)
	recovery = failed(recovery)
	return errors.Join(minting, recovery, failed(s.latchSupersededKeys(ctx)))
}

// latchSupersededKeys latches superseded server keys a destination at a time, in its workspace's
// turn. The destinations with more than one active server key are listed across workspaces, from
// their keys' index entries and never their installs, the workspaces whose turn came longest ago
// first, so however many destinations and keys an import gave a workspace, the others wait only
// for the workspaces ahead of them to have a turn each: the listing holds at most 100 of a
// workspace's destinations, those after the last its previous turn tried first. A workspace's turn
// is recorded before it is taken and has a share of latching's part of the pass, so one that fails
// or is slow costs only that share, and the step carries on with the next.
func (s *Service) latchSupersededKeys(ctx context.Context) error {
	rows, err := s.Store.Queries.SupersessionCandidates(ctx)
	if err != nil {
		return err
	}
	for start := 0; start < len(rows); {
		ws := rows[start].WorkspaceID
		end := start + 1
		for end < len(rows) && rows[end].WorkspaceID == ws {
			end++
		}
		destinations := rows[start:end]
		start = end
		_ = sweep.Item(ctx, "backup_key_supersession", ws, keyLatchShare, func(item context.Context) error {
			if err := s.Store.Queries.RecordKeyLatchTurn(item, ws); err != nil {
				return err
			}
			// A destination that fails leaves the workspace's others to go on, and the turn records
			// the last destination it tried before its share ran out, so the next goes on after it:
			// a destination that keeps failing can't keep the workspace's others from their turn.
			var failed error
			last := uuid.Nil
			for _, d := range destinations {
				err := s.latchSupersededDestination(item, ws, d.DestinationID)
				if item.Err() != nil {
					break
				}
				failed, last = errors.Join(failed, err), d.DestinationID
			}
			if last != uuid.Nil {
				// The progress is recorded even once latching's part of the pass has ended, as it
				// may have ended this turn, so a workspace whose turn comes last isn't sent back to
				// the same destinations each pass. It may overrun the part by a share at most.
				record, cancel := detachedFor(ctx, keyLatchShare)
				defer cancel()
				failed = errors.Join(failed, s.Store.Queries.RecordKeyLatchProgress(record, db.RecordKeyLatchProgressParams{WorkspaceID: ws, DestinationID: last}))
			}
			return failed
		})
		if ctx.Err() != nil {
			break
		}
	}
	return nil
}

// keyLatchBatch is how many of a destination's superseded keys one statement latches, a few tens
// of milliseconds' work, so a destination an import gave thousands of keys makes progress in each
// share it has rather than repeating one statement too big for it.
const keyLatchBatch = 1000

// latchSupersededDestination latches a destination's superseded keys a batch at a time, each
// batch committed in a workspace transaction of its own, until none is left or the share ends.
func (s *Service) latchSupersededDestination(ctx context.Context, ws, destination uuid.UUID) error {
	for ctx.Err() == nil {
		var n int64
		if err := s.Store.WorkspaceWriteTransaction(ctx, ws, func(tx pgx.Tx) (err error) {
			n, err = db.New(tx).LatchSupersededDestinationKeys(ctx, db.LatchSupersededDestinationKeysParams{WorkspaceID: ws, DestinationID: destination, Batch: keyLatchBatch})
			return err
		}); err != nil || n < keyLatchBatch {
			return err
		}
	}
	return nil
}

// queueRemints starts a re-mint job for each destination whose renewed server has no key, or
// whose key is due to be rotated, until no destination is woken or its part of the pass ends. Each
// look takes the readiest workspace's turn and moves it behind every workspace waiting before
// looking, under what is left of the workspace's keyRemintShare, so each workspace with a
// destination woken has one looked at before any has a second, and a look that fails or runs out
// of time costs only its workspace's turn. One whose looks have used its share, or whose
// destination woken is held by a write, sits out the rest of the pass. A look's failure is logged
// against its workspace and doesn't fail the pass.
func (s *Service) queueRemints(ctx context.Context) error {
	spent := map[uuid.UUID]time.Duration{}
	stalled := []uuid.UUID{}
	for ctx.Err() == nil {
		ws, err := s.Store.Queries.TakeRemintTurn(ctx, stalled)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		began := time.Now()
		looked := false
		err = sweep.Item(ctx, "backup_remint", ws, keyRemintShare-spent[ws], func(item context.Context) (err error) {
			looked, err = s.claimRemint(item, ws)
			return err
		})
		spent[ws] += time.Since(began)
		if err != nil || !looked || spent[ws] >= keyRemintShare {
			stalled = append(stalled, ws)
		}
	}
	return nil
}

// claimRemint holds a workspace's turn and looks at its destination woken longest ago, in two
// statements of one transaction, and queues the destination's re-mint if the look claimed it:
// claiming moves its next attempt on, so the claim and its job commit together.
func (s *Service) claimRemint(ctx context.Context, ws uuid.UUID) (looked bool, err error) {
	err = s.Store.TransactionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := q.LockRemintTurn(ctx, ws); err != nil {
			return err
		}
		look, err := q.ClaimTurnRemint(ctx, ws)
		if err != nil {
			return err
		}
		looked = look.Looked
		if look.ID == nil {
			return nil
		}
		return s.requestJob(ctx, tx, remintArgs{Workspace: ws, Destination: *look.ID}, &remintOpts)
	})
	return looked, err
}

// RevokeDueKeys revokes latched keys until none is due or ctx ends, which in the key sweep is when
// the pass does; it is the part of the pass that runs last. Each claim takes the readiest
// workspace's turn and moves it behind every workspace waiting before claiming, under what is left
// of the workspace's share of the pass (keyRevocationShare), so each workspace with a key due has
// one revoked before any has a second, and a claim or revocation that fails or is held up costs
// only its workspace's turn. A workspace whose revocations have used its share, whose turn
// found no key it could take, or whose claim or revocation failed, sits out the rest of the pass, so
// one failing account or held lock can't hold up another workspace's revocations. A failure is
// logged against its workspace and doesn't fail the pass. A claim delays its key, so none is made
// without keyRevocationAsk and keyRevocationRecord left, of the pass and of the workspace's share.
func (s *Service) RevokeDueKeys(ctx context.Context) error {
	spent := map[uuid.UUID]time.Duration{}
	stalled := []uuid.UUID{}
	for ctx.Err() == nil {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < keyRevocationAsk+keyRevocationRecord {
			return nil
		}
		ws, err := s.Store.Queries.TakeRevocationTurn(ctx, stalled)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			return nil
		} else if err != nil {
			return err
		}
		began := time.Now()
		claimed := false
		err = sweep.Item(ctx, "backup_key_revocation", ws, keyRevocationShare-spent[ws], func(item context.Context) error {
			k, err := s.claimRevocation(item, ws)
			if err != nil || k == nil {
				return err
			}
			claimed = true
			return s.revokeKey(item, *k)
		})
		spent[ws] += time.Since(began)
		// A share with too little left to ask AWS and record its answer is spent.
		if err != nil || !claimed || spent[ws] > keyRevocationShare-keyRevocationAsk-keyRevocationRecord {
			stalled = append(stalled, ws)
		}
	}
	return nil
}

// claimRevocation holds a workspace's turn and claims its key due longest, in two statements of one
// transaction: the claim reads the workspace's keys after its turn is held, so a write that brings
// a key due either committed before and is seen, or brings the turn forward as it commits, after
// the claim has moved it on. The key is nil when the turn found none to take, which still commits
// the turn's readiness put right.
func (s *Service) claimRevocation(ctx context.Context, ws uuid.UUID) (*db.ClaimTurnRevocationRow, error) {
	var key *db.ClaimTurnRevocationRow
	err := s.Store.Transaction(ctx, func(q *db.Queries) error {
		if _, err := q.LockRevocationTurn(ctx, ws); err != nil {
			return err
		}
		k, err := q.ClaimTurnRevocation(ctx, ws)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		key = &k
		return nil
	})
	return key, err
}

// A workspace's revocations may use keyRevocationShare of a pass. A key is claimed only with at
// least keyRevocationAsk to ask AWS and keyRevocationRecord to record what AWS answered; the record
// may take no longer, since one that doesn't wait for its workspace's lock takes milliseconds.
// Asking reads the account, opens its admin credential and confirms it with STS before the deny-all
// policy, so keyRevocationAsk is the least a claim is given, not what every revocation needs: one
// it cuts short keeps the claim's short delay and is asked again.
const (
	keyRevocationShare  = 2500 * time.Millisecond
	keyRevocationAsk    = time.Second
	keyRevocationRecord = 500 * time.Millisecond
)

// revokeKey revokes one latched key at AWS and records the outcome, both within ctx, the key's
// share of the pass. AWS is asked under all but keyRevocationRecord of it, so its answer is recorded
// even when AWS takes the rest. The record waits for the workspace's write lock no longer than
// keyRevocationRecord: a workspace that holds its own lock costs its turn little more than AWS's
// answer, and its key keeps the claim's short delay, so a later pass asks AWS again and finds the
// user missing. A missing user counts as revoked only once the admin credential is confirmed to
// answer for the account the key was minted in, since another account's credential would find
// every user missing, and only with the checks settleUnlisted makes, so a mint that never finished
// shows not_listed until its row is old enough.
func (s *Service) revokeKey(ctx context.Context, k db.ClaimTurnRevocationRow) error {
	asking, cancel := ctx, context.CancelFunc(func() {})
	if deadline, ok := ctx.Deadline(); ok {
		asking, cancel = context.WithDeadline(ctx, deadline.Add(-keyRevocationRecord))
	}
	var keys revocationKeys
	err := s.revokeAtAWS(asking, k, &keys)
	cut := err != nil && asking.Err() != nil
	cancel()
	if cut && !keys.counted {
		// The share ran out before AWS answered; the key keeps its claim's short delay and is tried
		// again. One that counted keys first records that it did (below), asking for a check.
		return nil
	}
	ctx, cancel = context.WithTimeout(ctx, keyRevocationRecord)
	defer cancel()
	return s.Store.WorkspaceWriteTransaction(ctx, k.WorkspaceID, func(tx pgx.Tx) error {
		q := db.New(tx)
		// Keys being deleted on the user, as the revocation counted, are confirmed gone by a check
		// that runs once its outcome is recorded, so it finds the user as the revocation left it
		// and the key revoked. A revocation recorded revoked asks for it too while keys being
		// deleted on its user are still shown, as after a retry of one whose record failed, which
		// counts nothing, its user gone. One that failed and counted nothing asks for none, so a
		// revocation that keeps failing doesn't hold its account to the check's cooldown.
		if keys.counted || err == nil && keys.pending {
			if err := q.RequestBackupStorageAccountCheck(ctx, db.RequestBackupStorageAccountCheckParams{WorkspaceID: k.WorkspaceID, ID: k.AccountID}); err != nil {
				return err
			}
			if err := s.queueAccountCheck(ctx, tx); err != nil {
				return err
			}
		}
		if err != nil {
			if cut {
				// Cut short after counting: the check is asked for, and the key keeps its claim's
				// short delay rather than a failed attempt.
				return nil
			}
			return q.RecordBackupStorageKeyFailure(ctx, db.RecordBackupStorageKeyFailureParams{WorkspaceID: k.WorkspaceID, ID: k.ID, LastError: fixedText(errorCode(err))})
		}
		destination, err := q.RecordBackupStorageKeyRevoked(ctx, db.RecordBackupStorageKeyRevokedParams{WorkspaceID: k.WorkspaceID, ID: k.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil || destination == nil {
			return err
		}
		// A failed create's placeholder goes once nothing of it is left to revoke.
		_, err = q.DeleteBackupPlaceholder(ctx, db.DeleteBackupPlaceholderParams{WorkspaceID: k.WorkspaceID, DestinationID: *destination})
		return err
	})
}

// revocationKeys is what a revocation found of the extra access keys on its user: whether it
// counted any, and whether keys on the user were being deleted when it began.
type revocationKeys struct{ counted, pending bool }

func (s *Service) revokeAtAWS(ctx context.Context, k db.ClaimTurnRevocationRow, keys *revocationKeys) error {
	account, err := s.Store.Queries.BackupStorageAccount(ctx, db.BackupStorageAccountParams{WorkspaceID: k.WorkspaceID, ID: k.AccountID})
	if err != nil {
		return err
	}
	keys.pending = slices.ContainsFunc(account.DeletingKeys, func(key string) bool {
		user, _, ok := splitDeletingKey(key)
		return ok && user == k.UserName
	})
	admin, err := s.adminCredential(ctx, keySweepPrincipal, k.WorkspaceID, account.ID, account.EncryptedCredential, "revoke")
	if err != nil {
		return err
	}
	defer clearCredential(&admin)
	id, err := s.AWS.Identify(ctx, admin)
	if err != nil {
		return err
	}
	if id.Account != account.AwsAccount {
		return errAccountMoved
	}
	err = s.AWS.Revoke(ctx, admin, awskeys.Path(k.WorkspaceID.String()), k.UserName, s.revocationDeleting(ctx, k, account, &keys.counted))
	if errors.Is(err, awskeys.ErrUnlisted) {
		return s.settleUnlisted(ctx, k, err)
	}
	if errors.Is(err, awskeys.ErrNotFound) {
		return nil
	}
	return err
}

// revocationDeleting is what a revocation does with its user's access keys before deleting them:
// it counts on the account, as a check counts the extra keys it deletes, every key other than the
// one management minted on the user, so the account shows them being deleted, raising
// backup_account, until a check confirms them gone and reports them; counted tells revokeKey to
// ask for that check. Only a key management minted and holds the id of has keys that are
// extra: a key latched before its mint finished may have a key the mint made, and a found user's
// keys go with it, which the check that found it reported.
func (s *Service) revocationDeleting(ctx context.Context, k db.ClaimTurnRevocationRow, account db.BackupStorageAccountRow, counted *bool) func([]string) error {
	if k.Purpose == "found" || !k.AccessKeyID.Valid {
		return nil
	}
	return func(ids []string) error {
		extra := []string{}
		for _, id := range ids {
			if id != k.AccessKeyID.String {
				extra = append(extra, deletingKey(k.UserName, id))
			}
		}
		if len(extra) == 0 {
			return nil
		}
		// Counted in the time the revocation has to ask AWS, so a count held up by a check
		// recording its account costs only its workspace's share of the pass. A count that can't
		// be written in it deletes nothing, and the revocation is retried.
		err := s.Store.Queries.CountBackupStorageAccountDeletedKeys(ctx, db.CountBackupStorageAccountDeletedKeysParams{WorkspaceID: k.WorkspaceID, ID: account.ID, Keys: extra})
		if err != nil {
			slog.Error("backup key revocation couldn't count access keys it deletes", "workspace", k.WorkspaceID, "account", account.ID, "keys", extra, diagnostic.Failure(err))
			return errors.Join(errAccountCount, err)
		}
		*counted = true
		return nil
	}
}

// settleUnlisted decides whether a key whose user IAM refuses by name and doesn't list under the
// workspace's path is revoked. That is how IAM answers for a missing user under a path-scoped
// admin policy, but also for one moved off the path, which keeps its keys.
//   - A key management holds the secret of is revoked once AWS no longer accepts the key itself.
//   - A found user is revoked: the account check listed it under the path, and only someone with
//     wider rights than the admin key could have moved it.
//   - A key whose mint never finished holds a secret nobody kept. Its user, if the mint made one,
//     was made after the key's row, so once the row is past the mint and a margin for ListUsers,
//     which can lag a create, the user would be listed.
func (s *Service) settleUnlisted(ctx context.Context, k db.ClaimTurnRevocationRow, unlisted error) error {
	switch {
	case k.EncryptedSecret != nil:
		works, err := s.keyWorks(ctx, k)
		if err != nil {
			return err
		} else if works {
			return errors.Join(unlisted, errKeyWorks)
		}
		return nil
	case k.Purpose == "found":
		return nil
	case time.Since(k.CreatedAt) > unlistedAfter:
		return nil
	}
	return unlisted
}

// unlistedAfter is how old a key's row must be before an unfinished mint's user that IAM refuses
// by name and doesn't list counts as gone.
const unlistedAfter = mintDeadline + 10*time.Minute

// errKeyWorks is a key AWS still accepts, though IAM refuses its user by name and doesn't list it
// under the workspace's path: someone with wider rights than the admin key moved the user.
var errKeyWorks = errors.New("AWS still accepts the key, whose user is no longer under the workspace's path")

// keyWorks opens k's secret and asks AWS whether it still accepts the key.
func (s *Service) keyWorks(ctx context.Context, k db.ClaimTurnRevocationRow) (bool, error) {
	item := secretbroker.Item{Kind: secretbroker.BackupStorageKey, ID: k.ID}
	session, err := s.Store.Broker.Begin(ctx, secretbroker.Request{Workspace: k.WorkspaceID, Purpose: secretbroker.Operate, Principal: keySweepPrincipal, Items: []secretbroker.Item{item}, Reason: "revoke"})
	if err != nil {
		return false, err
	}
	var a mintedAccess
	err = openIntegration(session, item, k.EncryptedSecret, &a)
	session.Close(ctx, secretbroker.UsedIf(err == nil))
	if err != nil {
		return false, err
	}
	key := awskeys.Credential{AccessKeyID: a.AccessKey, SecretAccessKey: a.SecretKey}
	a = mintedAccess{}
	defer clearCredential(&key)
	return s.AWS.KeyWorks(ctx, key)
}
