package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/diagnostic"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/astilbahq/astilba/services/platform/internal/sweep"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"
)

// The account check compares each storage account's users under its workspace's path with the
// keys management holds for it, once a day or when the owner asks. A restore can leave keys minted
// after its backup with no row, and a leaked admin credential can make users of its own, so a user
// with no row is reported unless it belongs to a listed peer installation, and the check deletes
// access keys management never made. See docs/backups.md#managed-keys.
type accountCheckArgs struct{}

func (accountCheckArgs) Kind() string { return "platform_backup_account_check_v1" }

func (accountCheckArgs) requestSubject() string { return "" }

type accountCheckWorker struct {
	river.WorkerDefaults[accountCheckArgs]
	service *Service
}

// A check lists a workspace's users and asks IAM about each one, which can take minutes, so a pass
// runs for longer than River leaves other jobs before rescuing them (see jobDeadline), and River
// rescues one only once it has ended.
func (w *accountCheckWorker) Timeout(*river.Job[accountCheckArgs]) time.Duration {
	return rescuedAfter(w.budget())
}

// budget is the longest a pass runs: the last check it starts may take its item's time, and
// overrun its listing's limit by the count of a key it was deleting; one that fails then gives its
// claim back. The requests the pass answered are completed in what the pass leaves.
func (*accountCheckWorker) budget() time.Duration {
	return accountCheckPass + accountCheckItem + accountCheckRecord + accountCheckRelease
}

const (
	accountCheckPass     = 5 * time.Minute  // no account check starts after this
	accountCheckLimit    = 3 * time.Minute  // one account's listing
	accountCheckRecord   = 30 * time.Second // recording what a check found, or a key it deleted
	accountCheckLease    = 10 * time.Minute // an unreported claim lapses, longer than a pass's budget
	accountCheckRelease  = 30 * time.Second // giving a claim back
	accountCheckCooldown = time.Minute      // an account is checked at most once in this
	accountUserLimit     = 1000             // users listed per account
	// accountCheckItem is the most one account's check takes from the others: the turns give
	// each workspace with a check due one before any has a second.
	accountCheckItem = accountCheckLimit + accountCheckRecord
)

// accountCheckNow queues at most one pass that hasn't finished. A pass that fails isn't retried:
// what it couldn't do is left due on the accounts, and the periodic pass a minute on does it.
var accountCheckNow = river.InsertOpts{MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: requestedStates}}

// accountCheckManagement is recorded on an account whose check failed in management rather than
// at AWS. The log says why.
const accountCheckManagement = "management_failed"

var accountCheckPrincipal = secretbroker.System("backup-account-check")

func (w *accountCheckWorker) Work(ctx context.Context, job *river.Job[accountCheckArgs]) error {
	return runRequested(ctx, w.service, job, &accountCheckNow, w.service.runAccountChecks)
}

// NextRetry retries within a minute a pass the previous release queued, which may make more than
// one attempt, so it doesn't hold the job's place for River's default backoff of hours; while it
// waits, a request runs a pass of its own (see requestedStates). A pass this release queues makes
// one attempt (accountCheckNow): each account's failure is retried from the account.
func (w *accountCheckWorker) NextRetry(job *river.Job[accountCheckArgs]) time.Time {
	return time.Now().Add(min(time.Duration(1)<<min(job.Attempt, 6)*time.Second, time.Minute))
}

// SetAccountCheckCooldown changes how often one account may be checked, for tests that check an
// account several times in a row.
func (s *Service) SetAccountCheckCooldown(d time.Duration) { s.checkCooldown.Store(int64(d)) }

// runAccountChecks checks the accounts whose checks are due, one at a time, until none is or the
// pass's time is up. The first pass since Start first gives the previous release's claims their
// lease, so one whose check died with that release lapses as it would have there. An account whose check fails in management records that and is due again
// later (ReleaseBackupStorageAccountCheck), so the pass goes on to the others and doesn't fail for
// it; only a failure of the pass's own work does.
func (s *Service) runAccountChecks(ctx context.Context) error {
	if !s.checkClaimsLapsed.Load() {
		if err := s.Store.Queries.LapseUnmarkedBackupStorageAccountClaims(ctx, accountCheckLease.Seconds()); err != nil {
			return err
		}
		s.checkClaimsLapsed.Store(true)
	}
	began := time.Now()
	tried := []uuid.UUID{}
	for time.Since(began) < accountCheckPass && ctx.Err() == nil {
		claimed, err := s.Store.Queries.ClaimDueBackupStorageAccountCheck(ctx, db.ClaimDueBackupStorageAccountCheckParams{LeaseSeconds: accountCheckLease.Seconds(), CooldownSeconds: time.Duration(s.checkCooldown.Load()).Seconds(), Tried: tried})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		tried = append(tried, claimed.ID)
		s.checkAccount(ctx, claimed)
	}
	return nil
}

// queueAccountCheck has the account check run now rather than at its next minute.
func (s *Service) queueAccountCheck(ctx context.Context, tx pgx.Tx) error {
	return s.requestJob(ctx, tx, accountCheckArgs{}, &accountCheckNow)
}

// queueAccountCheckAndKeySweep has both the account check and the key sweep run now, asked for
// together so that their slots are taken in the one order (see uniqueOrder).
func (s *Service) queueAccountCheckAndKeySweep(ctx context.Context, tx pgx.Tx) error {
	return s.requestJobs(ctx, tx, jobRequest{accountCheckArgs{}, &accountCheckNow}, jobRequest{keySweepArgs{}, &keySweepNow})
}

// checkAccount checks a claimed account as one item of the pass (sweep.Item), which logs a
// failure, and records what it found. A provider failure is recorded on the account, which raises
// backup_account. A failure in management gives the claim back, recorded on the account too; a
// check stopped with its pass is asked for again and records nothing.
func (s *Service) checkAccount(ctx context.Context, claim db.ClaimDueBackupStorageAccountCheckRow) {
	err := sweep.Item(ctx, "backup_account_check", claim.WorkspaceID, accountCheckItem, func(item context.Context) error {
		return s.checkClaimed(item, claim.WorkspaceID, claim.ID, claim.CheckClaim)
	})
	if err == nil {
		return
	}
	code := fixedText(accountCheckManagement)
	if ctx.Err() != nil {
		code = pgtype.Text{}
	}
	// A claim that can't be given back lapses (see accountCheckLease).
	release, cancel := detachedFor(ctx, accountCheckRelease)
	defer cancel()
	if err = s.Store.WorkspaceWriteTransaction(release, claim.WorkspaceID, func(tx pgx.Tx) error {
		return db.New(tx).ReleaseBackupStorageAccountCheck(release, db.ReleaseBackupStorageAccountCheckParams{WorkspaceID: claim.WorkspaceID, ID: claim.ID, CheckClaim: claim.CheckClaim, CheckError: code})
	}); err != nil {
		slog.Error("backup account check claim not given back", "workspace", claim.WorkspaceID, "account", claim.ID, diagnostic.Failure(err))
	}
}

// checkClaimed checks an account under its claim. Its result is recorded unless a later claim has
// replaced this one: that check read IAM after this one did, and this one's older listing,
// recorded after it, could show a user made again under its name as the old one, with the owner's
// acknowledgement of it. A request since doesn't stop it recording, so asking for checks can't
// keep every check from reporting; the check that answers the request reports after it. Claims
// are counted rather than timed, so a clock that steps back can't make one look replaced.
func (s *Service) checkClaimed(ctx context.Context, ws, id uuid.UUID, claim int64) error {
	account, err := s.Store.Queries.BackupStorageAccount(ctx, db.BackupStorageAccountParams{WorkspaceID: ws, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	work, cancel := context.WithTimeout(ctx, accountCheckLimit)
	defer cancel()
	result, checkErr := s.listAccount(work, account)
	if checkErr != nil && (ctx.Err() != nil || !providerFailure(checkErr)) {
		return errors.Join(ctx.Err(), checkErr)
	}
	// What the check found is recorded even once its pass has ended, but a held lock can cost the
	// other workspaces only accountCheckRecord.
	record, cancelRecord := detachedFor(ctx, accountCheckRecord)
	defer cancelRecord()
	return s.Store.WorkspaceWriteTransaction(record, ws, func(tx pgx.Tx) error {
		q := db.New(tx)
		// The account is locked first, as the owner's changes to it lock it before asking for
		// jobs, and nothing is settled for a claim a later one replaced. The keys being deleted
		// can't change while it is held, before the record takes off those this check carries.
		deleting, err := q.HoldBackupStorageAccountClaim(record, db.HoldBackupStorageAccountClaimParams{WorkspaceID: ws, ID: id, CheckClaim: claim})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		code, carried := pgtype.Text{}, []string{}
		raw := account.Report
		if checkErr != nil {
			// A failed check keeps what the last one found, as it was written. The keys being
			// deleted stay, which the account shows and alerts for, until a check confirms them
			// gone.
			code = fixedText(errorCode(checkErr))
			if len(raw) == 0 {
				raw = []byte("{}")
			}
		} else {
			// The report carries the keys this check confirmed gone. One it couldn't, or one
			// another check counted since it listed, stays being deleted.
			for _, key := range deleting {
				if result.gone[key] {
					carried = append(carried, key)
				}
			}
			report, err := s.settleAccount(record, tx, account, result, len(carried))
			if err != nil {
				return err
			}
			if raw, err = stablejson.Marshal(report); err != nil {
				return err
			}
		}
		return q.RecordBackupStorageAccountCheck(record, db.RecordBackupStorageAccountCheckParams{WorkspaceID: ws, ID: id, Generation: account.Generation, CheckClaim: claim, CheckError: code, Report: raw, Carried: carried})
	})
}

// providerFailure says whether a check failed at AWS, which is recorded on the account as the
// check's result, rather than in management, which gives the claim back (checkAccount).
func providerFailure(err error) bool {
	if errors.Is(err, errAccountCount) {
		return false
	}
	for _, e := range []error{awskeys.ErrCredential, awskeys.ErrDenied, awskeys.ErrNotFound, awskeys.ErrUnavailable, awskeys.ErrNotAdmin, awskeys.ErrConflict, errAccountMoved, context.DeadlineExceeded} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// accountListing is what AWS said about an account's users, with the keys management held once
// the listing was done: every key's row is written before its user is created, so a user created
// during the listing is never taken for one management doesn't know.
type accountListing struct {
	began     time.Time
	installed uuid.UUID
	users     []awskeys.User
	truncated bool
	keys      []db.AccountBackupStorageKeysRow
	missing   map[string]bool // known active users that IAM confirmed gone
	// found are the access keys of each user with the boundary that management has no row for,
	// which an acknowledgement of a peer's user covers.
	found map[string][]string
	// gone are the extra access keys being deleted, user/id, that the check confirmed gone, by
	// deleting them or finding them gone; its report carries those it held.
	gone map[string]bool
}

func (s *Service) listAccount(ctx context.Context, account db.BackupStorageAccountRow) (accountListing, error) {
	ws := account.WorkspaceID
	l := accountListing{began: time.Now(), missing: map[string]bool{}, found: map[string][]string{}, gone: map[string]bool{}}
	var err error
	if l.installed, err = s.Store.Queries.InstallationID(ctx); err != nil {
		return l, err
	}
	admin, err := s.adminCredential(ctx, accountCheckPrincipal, ws, account.ID, account.EncryptedCredential, "account-check")
	if err != nil {
		return l, err
	}
	defer clearCredential(&admin)
	who, err := s.AWS.Identify(ctx, admin)
	if err != nil {
		return l, err
	}
	// Another account's credential would find none of this account's users.
	if who.Account != account.AwsAccount {
		return l, errAccountMoved
	}
	// listedKeys are the access keys of each user whose keys the check listed, less those it
	// deleted.
	listedKeys := map[string][]string{}
	if err = s.settleDeletingKeys(ctx, &l, account, admin, listedKeys); err != nil {
		return l, err
	}
	if l.users, err = s.AWS.Users(ctx, admin, awskeys.Path(ws.String()), accountUserLimit); err != nil {
		return l, err
	}
	l.truncated = len(l.users) >= accountUserLimit
	if l.keys, err = s.Store.Queries.AccountBackupStorageKeys(ctx, db.AccountBackupStorageKeysParams{WorkspaceID: ws, AccountID: account.ID}); err != nil {
		return l, err
	}
	listed := map[string]bool{}
	for _, u := range l.users {
		listed[u.Name] = true
	}
	for _, k := range l.keys {
		if k.State != "active" || !k.AccessKeyID.Valid {
			continue
		}
		if !listed[k.UserName] {
			// A listing can lag a create, so only a key activated well before it began is
			// asked about, and only IAM's answer for the user, confirmed by a second listing
			// when IAM refuses it by name, counts. A user moved off the path seems missing too;
			// the sweep revokes its key only once AWS no longer accepts it.
			if l.truncated || k.ActivatedAt == nil || k.ActivatedAt.After(l.began.Add(-time.Hour)) {
				continue
			}
			exists, err := s.AWS.UserExists(ctx, admin, awskeys.Path(ws.String()), k.UserName)
			if err != nil {
				return l, err
			}
			if !exists {
				l.missing[k.UserName] = true
			}
			continue
		}
		// Management mints one access key per user, so any other was never its own.
		ids, ok := listedKeys[k.UserName]
		if !ok {
			if ids, err = s.AWS.AccessKeys(ctx, admin, k.UserName); err != nil {
				return l, err
			}
		}
		for _, other := range ids {
			if other != k.AccessKeyID.String {
				if err = s.deleteExtraKey(ctx, &l, account, admin, k.UserName, other); err != nil {
					return l, err
				}
			}
		}
	}
	// Any found user can belong to a peer, now or once its installation is added. An
	// acknowledgement covers the keys it has, so one given another raises the alert again. A
	// user without the boundary can't be acknowledged.
	known := map[string]bool{}
	for _, k := range l.keys {
		known[k.UserName] = true
	}
	gone := map[string]bool{}
	for _, u := range l.users {
		if known[u.Name] || u.Boundary != account.Boundary {
			continue
		}
		ids, ok := listedKeys[u.Name]
		var err error
		if !ok {
			ids, err = s.AWS.AccessKeys(ctx, admin, u.Name)
		}
		if errors.Is(err, awskeys.ErrNotFound) || errors.Is(err, awskeys.ErrDenied) {
			// A user deleted since the listing is left out, as the listing leaves out one
			// deleted while it runs, however IAM answers for it by name.
			exists, existsErr := s.AWS.UserExists(ctx, admin, awskeys.Path(ws.String()), u.Name)
			if existsErr != nil {
				return l, existsErr
			}
			if !exists {
				gone[u.Name] = true
				continue
			}
		}
		if err != nil {
			return l, err
		}
		ids = slices.Sorted(slices.Values(ids))
		l.found[u.Name] = ids
	}
	l.users = slices.DeleteFunc(l.users, func(u awskeys.User) bool { return gone[u.Name] })
	return l, nil
}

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
			if err := s.deleteExtraKey(ctx, l, account, admin, user, id); err != nil {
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
// there.
func (s *Service) deleteExtraKey(ctx context.Context, l *accountListing, account db.BackupStorageAccountRow, admin awskeys.Credential, user, id string) error {
	key := deletingKey(user, id)
	if err := s.countDeletedKey(ctx, account, user, key, true); err != nil {
		return err
	}
	if err := s.AWS.DeleteAccessKey(ctx, admin, user, id); err != nil {
		if refused(err) {
			err = errors.Join(err, s.countDeletedKey(ctx, account, user, key, false))
		}
		return err
	}
	l.gone[key] = true
	return nil
}

// deletingKey is how a key being deleted is kept: its user's name, which IAM doesn't let hold a
// slash, and its id.
func deletingKey(user, id string) string { return user + "/" + id }

func splitDeletingKey(key string) (user, id string, ok bool) {
	i := strings.LastIndexByte(key, '/')
	return key[:max(i, 0)], key[i+1:], i > 0 && i < len(key)-1
}

// countDeletedKey counts an extra access key, user/id, the check is about to delete, so it is
// shown until a check confirms it gone, whether or not this check reports, or takes back one AWS
// refused to delete (counted false). It is written even once the check's time is up, and needs
// no workspace lock: the account's row lock orders it with a report (see
// CountBackupStorageAccountDeletedKey). A count that can't be written fails the check in
// management, before the key is deleted; a refusal that can't be taken back leaves the key
// counted, and the log names its user.
func (s *Service) countDeletedKey(ctx context.Context, account db.BackupStorageAccountRow, user, key string, counted bool) error {
	count, cancel := detachedFor(ctx, accountCheckRecord)
	defer cancel()
	var err error
	if counted {
		err = s.Store.Queries.CountBackupStorageAccountDeletedKey(count, db.CountBackupStorageAccountDeletedKeyParams{WorkspaceID: account.WorkspaceID, ID: account.ID, Key: key})
	} else {
		err = s.Store.Queries.UncountBackupStorageAccountDeletedKey(count, db.UncountBackupStorageAccountDeletedKeyParams{WorkspaceID: account.WorkspaceID, ID: account.ID, Key: key})
	}
	if err == nil {
		return nil
	}
	slog.Error("backup account check couldn't count an access key it deletes", "workspace", account.WorkspaceID, "account", account.ID, "user", user, "counted", counted, diagnostic.Failure(err))
	return errors.Join(errAccountCount, err)
}

// errAccountCount marks a failure to count a deleted key, which is management's, whatever error
// the database gave (see providerFailure).
var errAccountCount = errors.New("counting a deleted access key")

// refused is an AWS answer that it didn't make a call, rather than a failure to answer.
func refused(err error) bool {
	return errors.Is(err, awskeys.ErrCredential) || errors.Is(err, awskeys.ErrDenied)
}

// settleAccount records what a listing found, in the account's workspace's turn, and returns the
// report: found users, latching those this installation's revoked servers held, known keys IAM no
// longer has or still has, and the extra access keys it confirmed deleted.
func (s *Service) settleAccount(ctx context.Context, tx pgx.Tx, account db.BackupStorageAccountRow, l accountListing, deleted int) (accountReport, error) {
	ws, q := account.WorkspaceID, db.New(tx)
	report := accountReport{Found: []api.BackupStorageFoundUser{}, ExtraKeysDeleted: deleted, Alert: deleted > 0}
	servers, err := q.WorkspaceServerStates(ctx, ws)
	if err != nil {
		return report, err
	}
	revoked := map[string]bool{}
	for _, sv := range servers {
		revoked[sv.ID.String()] = sv.Revoked
	}
	known := map[string]db.AccountBackupStorageKeysRow{}
	for _, k := range l.keys {
		known[k.UserName] = k
	}
	for _, k := range l.keys {
		if l.missing[k.UserName] {
			if _, err := q.LatchBackupStorageKey(ctx, db.LatchBackupStorageKeyParams{WorkspaceID: ws, ID: k.ID, LastError: fixedText("user_missing")}); err != nil {
				return report, err
			}
		}
	}
	latched := false
	for _, u := range l.users {
		if k, ok := known[u.Name]; ok {
			// A user recorded revoked over an hour ago that IAM still lists is revoked again.
			if k.State == "revoked" && k.RevokedAt != nil && k.RevokedAt.Before(l.began.Add(-time.Hour)) {
				n, err := q.RelatchRevokedBackupStorageKey(ctx, db.RelatchRevokedBackupStorageKeyParams{WorkspaceID: ws, ID: k.ID})
				if err != nil {
					return report, err
				}
				latched = latched || n > 0
			}
			continue
		}
		found := api.BackupStorageFoundUser{Id: foundUserID(account.ID, u.Name, u.ID), UserName: u.Name, UserId: u.ID, AccessKeyIds: []string{}, InstallationId: u.Tags["astilba:installation"], ServerId: u.Tags["astilba:server"], Bounded: u.Boundary == account.Boundary}
		if ids, ok := l.found[u.Name]; ok {
			found.AccessKeyIds = ids
		}
		found.Peer = isPeer(found.InstallationId, account.Peers)
		switch {
		case !found.Bounded:
			// A user without the boundary isn't confined to backups, whatever its tags say.
			report.Alert = true
		case found.InstallationId == l.installed.String() && revoked[found.ServerId]:
			tags, err := stablejson.Marshal(map[string]string{"astilba:installation": found.InstallationId, "astilba:server": found.ServerId})
			if err != nil {
				return report, err
			}
			if _, err = q.InsertFoundBackupStorageKey(ctx, db.InsertFoundBackupStorageKeyParams{ID: uuid.New(), WorkspaceID: ws, AccountID: account.ID, UserName: u.Name, FoundTags: tags}); err != nil {
				return report, err
			}
			found.Revoking, latched = true, true
		case found.Peer:
			// A peer's user raises backup_peer_user until the owner acknowledges it.
		default:
			report.Alert = true
		}
		report.Found = append(report.Found, found)
	}
	if latched || len(l.missing) > 0 {
		return report, s.queueKeySweep(ctx, tx)
	}
	return report, nil
}
