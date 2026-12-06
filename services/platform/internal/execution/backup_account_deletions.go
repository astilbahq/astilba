package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/diagnostic"
	"github.com/jackc/pgx/v5/pgtype"
)

// The extra access keys the account check and revocations delete: keys on management's users
// that management never made. Each is counted on its account before it is deleted, shown being
// deleted until a check confirms it gone, and then reported once. See backup_account_check.go and
// docs/backups.md#managed-keys.

// settleDeletingKeys looks up the keys checks are deleting, by their users' names, before the
// rest of the check: they may still work, and are few, so a check that runs out of time listing a
// large account still deletes them first, though only a check that completes reports them. Each
// user's keys it lists, less those it deletes, are kept in listedKeys for the rest of the check.
func (s *Service) settleDeletingKeys(ctx context.Context, l *accountListing, account db.BackupStorageAccountRow, admin awskeys.Credential, listedKeys map[string][]string) error {
	var revoked map[string]bool
	unseen := map[string]bool{}
	for _, key := range account.DeletingKeys {
		user, id, ok := splitDeletingKey(key)
		if !ok {
			continue
		}
		if unseen[user] {
			l.gone[key] = revoked[user]
			continue
		}
		ids, ok := listedKeys[user]
		if !ok {
			var err error
			ids, err = s.AWS.AccessKeys(ctx, admin, user)
			if errors.Is(err, awskeys.ErrDenied) {
				// IAM may answer for a user gone from the path either way (see ErrUnlisted); a
				// refusal for one it still lists fails the check. A key is being deleted only
				// on a user management minted, whose revocation is recorded once it deleted the
				// user's keys, found the user gone, or, for one IAM refuses by name and doesn't
				// list, found management's own key no longer accepted (settleUnlisted): the
				// user is gone, or someone with wider rights than the admin key's took it over,
				// who can make keys no check sees. Until then, as for a user moved off the path,
				// which keeps its keys, the key stays shown.
				exists, existsErr := s.AWS.UserExists(ctx, admin, awskeys.Path(account.WorkspaceID.String()), user)
				if existsErr != nil {
					return existsErr
				}
				if !exists {
					if revoked == nil {
						if revoked, err = s.revokedUsers(ctx, account); err != nil {
							return err
						}
					}
					unseen[user] = true
					l.gone[key] = revoked[user]
					continue
				}
			}
			if errors.Is(err, awskeys.ErrNotFound) {
				l.gone[key] = true
				continue
			}
			if err != nil {
				return err
			}
		}
		if slices.Contains(ids, id) {
			err := s.deleteExtraKey(ctx, l, account, admin, user, id)
			if errors.Is(err, errUserLeft) {
				// The user left the path since its keys were listed: its keys are confirmed gone
				// as for one IAM refused by name.
				if revoked == nil {
					if revoked, err = s.revokedUsers(ctx, account); err != nil {
						return err
					}
				}
				unseen[user] = true
				l.gone[key] = revoked[user]
				delete(listedKeys, user)
				continue
			} else if err != nil {
				return err
			}
			ids = slices.DeleteFunc(slices.Clone(ids), func(other string) bool { return other == id })
		}
		l.gone[key] = true
		listedKeys[user] = ids
	}
	return nil
}

// revokedUsers are the account's users whose keys management recorded revoked.
func (s *Service) revokedUsers(ctx context.Context, account db.BackupStorageAccountRow) (map[string]bool, error) {
	keys, err := s.Store.Queries.AccountBackupStorageKeys(ctx, db.AccountBackupStorageKeysParams{WorkspaceID: account.WorkspaceID, AccountID: account.ID})
	revoked := map[string]bool{}
	for _, k := range keys {
		revoked[k.UserName] = k.State == "revoked"
	}
	return revoked, err
}

// deleteExtraKey deletes an access key management never made on one of its users. It is counted
// first, so the deletion is shown even if nothing can be written once it is made, until a check
// confirms the key gone; one whose deletion fails, and so may have been made, stays counted, and
// a later check confirms it gone or deletes it. One AWS refused is taken back, as the key is still
// there. AccessDenied for a user no longer listed under the path isn't a refusal: IAM may answer
// so for a user deleted meanwhile, as by a revocation, which deleted the key too, or for one moved
// off the path, which keeps it. The key stays counted, unconfirmed, until a check confirms it
// gone (settleDeletingKeys), and deleteExtraKey reports errUserLeft.
func (s *Service) deleteExtraKey(ctx context.Context, l *accountListing, account db.BackupStorageAccountRow, admin awskeys.Credential, user, id string) error {
	key := deletingKey(user, id)
	if err := s.countDeletedKeys(ctx, account, []string{key}, true); err != nil {
		return err
	}
	if err := s.AWS.DeleteAccessKey(ctx, admin, user, id); err != nil {
		if errors.Is(err, awskeys.ErrDenied) {
			exists, existsErr := s.AWS.UserExists(ctx, admin, awskeys.Path(account.WorkspaceID.String()), user)
			if existsErr != nil {
				return errors.Join(err, existsErr)
			} else if !exists {
				return errUserLeft
			}
		}
		if refused(err) {
			err = errors.Join(err, s.countDeletedKeys(ctx, account, []string{key}, false))
		}
		return err
	}
	l.gone[key] = true
	return nil
}

// errUserLeft is a user the check listed that IAM no longer lists under the path.
var errUserLeft = errors.New("the user is no longer listed under the workspace's path")

// iamUserID is an IAM user ID as a row keeps it: none when AWS gave none.
func iamUserID(id string) pgtype.Text { return pgtype.Text{String: id, Valid: id != ""} }

// deletingKey is how a key being deleted is kept: its user's name, which IAM doesn't let hold a
// slash, and its id.
func deletingKey(user, id string) string { return user + "/" + id }

func splitDeletingKey(key string) (user, id string, ok bool) {
	i := strings.LastIndexByte(key, '/')
	return key[:max(i, 0)], key[i+1:], i > 0 && i < len(key)-1
}

// countDeletedKeys counts extra access keys, each user/id, that a check or a revocation is about
// to delete, so they are shown until a check confirms them gone, whether or not this check
// reports, or takes back one AWS refused to delete (counted false). It is written even once the
// caller's time is up, and needs no workspace lock: the account's row lock orders it with a
// report (see CountBackupStorageAccountDeletedKeys). A count that can't be written fails the
// caller in management, before any key is deleted; a refusal that can't be taken back leaves the
// key counted, and the log names it.
func (s *Service) countDeletedKeys(ctx context.Context, account db.BackupStorageAccountRow, keys []string, counted bool) error {
	count, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountCheckRecord)
	defer cancel()
	var err error
	if counted {
		err = s.Store.Queries.CountBackupStorageAccountDeletedKeys(count, db.CountBackupStorageAccountDeletedKeysParams{WorkspaceID: account.WorkspaceID, ID: account.ID, Keys: keys})
	} else {
		for _, key := range keys {
			err = errors.Join(err, s.Store.Queries.UncountBackupStorageAccountDeletedKey(count, db.UncountBackupStorageAccountDeletedKeyParams{WorkspaceID: account.WorkspaceID, ID: account.ID, Key: key}))
		}
	}
	if err == nil {
		return nil
	}
	slog.Error("backup storage account couldn't count access keys it deletes", "workspace", account.WorkspaceID, "account", account.ID, "keys", keys, "counted", counted, diagnostic.Failure(err))
	return errors.Join(errAccountCount, err)
}

// errAccountCount marks a failure to count a deleted key, which is management's, whatever error
// the database gave (see providerFailure).
var errAccountCount = errors.New("counting a deleted access key")

// refused is an AWS answer that it didn't make a call, rather than a failure to answer.
func refused(err error) bool {
	return errors.Is(err, awskeys.ErrCredential) || errors.Is(err, awskeys.ErrDenied)
}
