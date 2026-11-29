package execution

import (
	"context"
	"errors"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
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
	// first, so the keys it latches are revoked in the same pass. Installs have a bounded part
	// of the pass, so revocation, which takes the rest, can't be held up by them, nor hold them
	// up while the rotations they finish keep old keys active.
	return errors.Join(s.latchDerivedKeys(ctx), s.queueRemints(ctx), s.queueKeyInstalls(ctx), s.revokeDueKeys(ctx))
}

// latchDerivedKeys latches the keys whose rows say they are done with: keys still minting past
// their deadline, recovery keys whose operation has ended however it ended, and server keys
// replaced by a newer one that their holder has installed (see SupersededServerKeys). A rotation
// leaves two active server keys until then, as does a management recovery that merges two
// histories, each of which re-minted the destination. Only keys that can be latched are listed,
// so destinations whose servers haven't installed their new key yet can't crowd the others out.
// The listing is read across workspaces, outside their turns, so each key is latched only if its
// own workspace's turn still finds it superseded.
func (s *Service) latchDerivedKeys(ctx context.Context) error {
	if _, err := s.Store.Queries.LatchExpiredMintingKeys(ctx); err != nil {
		return err
	}
	if _, err := s.Store.Queries.LatchEndedRecoveryKeys(ctx); err != nil {
		return err
	}
	rows, err := s.Store.Queries.SupersededServerKeys(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return nil
		}
		if err = s.Store.WorkspaceWriteTransaction(ctx, row.WorkspaceID, func(tx pgx.Tx) error {
			_, err := db.New(tx).LatchSupersededServerKey(ctx, db.LatchSupersededServerKeyParams(row))
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// queueRemints starts a re-mint job for each destination whose renewed server has no key, or
// whose key is due to be rotated.
func (s *Service) queueRemints(ctx context.Context) error {
	for range 20 {
		if ctx.Err() != nil {
			return nil
		}
		// Claiming moves the destination's next attempt on, so the claim and its job commit
		// together.
		due := true
		err := s.Store.TransactionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			claimed, err := q.ClaimDueBackupRemint(ctx)
			if errors.Is(err, pgx.ErrNoRows) {
				due = false
				return nil
			} else if err != nil {
				return err
			}
			return s.requestJob(ctx, tx, remintArgs{Workspace: claimed.WorkspaceID, Destination: claimed.ID}, &remintOpts)
		})
		if err != nil || !due {
			return err
		}
	}
	return nil
}

// revokeDueKeys revokes latched keys until none is due or the pass ends. A workspace whose keys
// have used one item's share sits out the rest of the pass, so one failing account can't hold up
// another workspace's revocations.
func (s *Service) revokeDueKeys(ctx context.Context) error {
	spent := map[uuid.UUID]time.Duration{}
	stalled := []uuid.UUID{}
	for {
		k, err := s.Store.Queries.ClaimDueBackupStorageKey(ctx, stalled)
		if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		began := time.Now()
		_ = sweep.Item(ctx, "backup_key_revocation", k.WorkspaceID, sweepItemLimit-spent[k.WorkspaceID], func(item context.Context) error {
			return s.revokeKey(item, k)
		})
		spent[k.WorkspaceID] += time.Since(began)
		if spent[k.WorkspaceID] >= sweepItemLimit {
			stalled = append(stalled, k.WorkspaceID)
		}
	}
}

// revokeKey revokes one latched key at AWS and records the outcome. A missing user counts as
// revoked only once the admin credential is confirmed to answer for the account the key was
// minted in: another account's credential would find every user missing.
func (s *Service) revokeKey(ctx context.Context, k db.ClaimDueBackupStorageKeyRow) error {
	err := s.revokeAtAWS(ctx, k)
	if ctx.Err() != nil && err != nil {
		// The pass ran out of time; the key keeps its claim's short delay and is tried again.
		return nil
	}
	// What AWS answered is recorded even once the pass has run out of time.
	work := context.WithoutCancel(ctx)
	return s.Store.WorkspaceWriteTransaction(work, k.WorkspaceID, func(tx pgx.Tx) error {
		q := db.New(tx)
		if err != nil {
			return q.RecordBackupStorageKeyFailure(work, db.RecordBackupStorageKeyFailureParams{WorkspaceID: k.WorkspaceID, ID: k.ID, LastError: fixedText(errorCode(err))})
		}
		destination, err := q.RecordBackupStorageKeyRevoked(work, db.RecordBackupStorageKeyRevokedParams{WorkspaceID: k.WorkspaceID, ID: k.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil || destination == nil {
			return err
		}
		// A failed create's placeholder goes once nothing of it is left to revoke.
		_, err = q.DeleteBackupPlaceholder(work, db.DeleteBackupPlaceholderParams{WorkspaceID: k.WorkspaceID, DestinationID: *destination})
		return err
	})
}

func (s *Service) revokeAtAWS(ctx context.Context, k db.ClaimDueBackupStorageKeyRow) error {
	account, err := s.Store.Queries.BackupStorageAccount(ctx, db.BackupStorageAccountParams{WorkspaceID: k.WorkspaceID, ID: k.AccountID})
	if err != nil {
		return err
	}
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
	err = s.AWS.Revoke(ctx, admin, awskeys.Path(k.WorkspaceID.String()), k.UserName)
	if errors.Is(err, awskeys.ErrUnlisted) {
		return s.settleUnlisted(ctx, k, err)
	}
	if errors.Is(err, awskeys.ErrNotFound) {
		return nil
	}
	return err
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
func (s *Service) settleUnlisted(ctx context.Context, k db.ClaimDueBackupStorageKeyRow, unlisted error) error {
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
func (s *Service) keyWorks(ctx context.Context, k db.ClaimDueBackupStorageKeyRow) (bool, error) {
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
