package execution

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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
	// recreated are the listed users with the name of one of the account's rows that aren't the
	// user management made (madeAgain). They are reported as found, with their keys in found.
	recreated map[string]bool
	// proven are the IAM user IDs, by name, of rows that had none, whose own access key the check
	// found on their user.
	proven map[string]string
}

// madeAgain says whether a listed user with the name of one of the account's rows isn't the user
// management made, but one made again under its name, as someone holding the admin key can. IAM
// gives each user it creates a new ID, and listing lag can only show the old one, so a row whose
// ID management learned is compared by it, whatever the row's state. A revoked row without one,
// minted or found by an older release, is compared by time: a user IAM still lists an hour after
// management recorded it revoked, which listing lag can't explain, counts as made again. Without
// an ID management can't tell it from its own user moved off the path and back, so it reports it
// either way.
func madeAgain(k db.AccountBackupStorageKeysRow, u awskeys.User, began time.Time) bool {
	if k.IamUserID.Valid {
		return k.IamUserID.String != u.ID
	}
	return k.State == "revoked" && k.RevokedAt != nil && k.RevokedAt.Before(began.Add(-time.Hour))
}

// inspected says whether the check looks for extra access keys on a row's listed user: any key
// other than the row's own was never management's. A row still minting, or latched before its
// mint finished, has no key of its own yet, and a mint may still be making one. A found user's
// keys go with it, and the check reported them when it found it.
func inspected(k db.AccountBackupStorageKeysRow) bool {
	return k.Purpose != "found" && k.State != "minting" && k.AccessKeyID.Valid
}

func (s *Service) listAccount(ctx context.Context, account db.BackupStorageAccountRow) (accountListing, error) {
	ws := account.WorkspaceID
	l := accountListing{began: time.Now(), missing: map[string]bool{}, found: map[string][]string{}, gone: map[string]bool{}, recreated: map[string]bool{}, proven: map[string]string{}}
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
	rows := map[string]db.AccountBackupStorageKeysRow{}
	for _, k := range l.keys {
		rows[k.UserName] = k
		if k.State != "active" || !k.AccessKeyID.Valid || listed[k.UserName] {
			continue
		}
		// A listing can lag a create, so only a key activated well before it began is asked
		// about, and only IAM's answer for the user, confirmed by a second listing when IAM
		// refuses it by name, counts. A user moved off the path seems missing too; the sweep
		// revokes its key only once AWS no longer accepts it.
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
	}
	// Management's own users are inspected first, so their extra keys are deleted before any
	// found user's keys are listed. A user deleted since the listing is left out, as the listing
	// leaves out one deleted while it runs.
	gone := map[string]bool{}
	again := map[string]bool{}
	for _, u := range l.users {
		k, known := rows[u.Name]
		if !known {
			continue
		} else if madeAgain(k, u, l.began) {
			again[u.Name] = true
			continue
		}
		// Management mints one access key per user, so any other on a user it made, whatever
		// the row's state, was never its own: a revocation that keeps failing leaves the user
		// to whoever holds the admin key, as an active key does. The admin key can't reach a
		// user without the boundary, whose revocation then keeps failing and raises the alert
		// itself, so only an active key's user, which management still relies on, fails the
		// check for it.
		if !inspected(k) || k.State != "active" && u.Boundary != account.Boundary {
			continue
		}
		// The row's own key on the user proves the user listed is the one management made only
		// in a listing of its keys made after the user listing: a user deleted and made again
		// since keys listed before it, as settleDeletingKeys's, would take the proof.
		ids, exists, err := s.listedUserKeys(ctx, admin, ws, u.Name, listedKeys, !k.IamUserID.Valid)
		if err != nil {
			return l, err
		} else if !exists {
			gone[u.Name] = true
			continue
		}
		if !k.IamUserID.Valid && slices.Contains(ids, k.AccessKeyID.String) {
			l.proven[u.Name] = u.ID
		}
		for _, other := range ids {
			if other == k.AccessKeyID.String {
				continue
			}
			if err = s.deleteExtraKey(ctx, &l, account, admin, u.Name, other); errors.Is(err, errUserLeft) {
				gone[u.Name] = true
				break
			} else if err != nil {
				return l, err
			}
		}
	}
	for _, u := range l.users {
		if _, known := rows[u.Name]; known && !again[u.Name] {
			continue
		}
		// Any found user can belong to a peer, now or once its installation is added. An
		// acknowledgement covers the keys it has, so one given another raises the alert again. A
		// user without the boundary can't be acknowledged, or reached with the admin key. A user
		// made again under one of management's names is reported with its keys too.
		if again[u.Name] {
			l.recreated[u.Name] = true
		}
		if u.Boundary != account.Boundary {
			continue
		}
		ids, exists, err := s.listedUserKeys(ctx, admin, ws, u.Name, listedKeys, false)
		if err != nil {
			return l, err
		} else if !exists {
			gone[u.Name] = true
			continue
		}
		l.found[u.Name] = slices.Sorted(slices.Values(ids))
	}
	l.users = slices.DeleteFunc(l.users, func(u awskeys.User) bool { return gone[u.Name] })
	return l, nil
}

// listedUserKeys lists the access keys of a user the check listed, or reports it gone when it was
// deleted since, however IAM answers for it by name. Keys settleDeletingKeys already listed, less
// those it deleted, are taken from listedKeys, unless fresh asks for a listing made after the
// user listing.
func (s *Service) listedUserKeys(ctx context.Context, admin awskeys.Credential, ws uuid.UUID, user string, listedKeys map[string][]string, fresh bool) ([]string, bool, error) {
	if ids, ok := listedKeys[user]; ok && !fresh {
		return ids, true, nil
	}
	ids, err := s.AWS.AccessKeys(ctx, admin, user)
	if errors.Is(err, awskeys.ErrNotFound) || errors.Is(err, awskeys.ErrDenied) {
		exists, existsErr := s.AWS.UserExists(ctx, admin, awskeys.Path(ws.String()), user)
		if existsErr != nil {
			return nil, false, existsErr
		} else if !exists {
			return nil, false, nil
		}
	}
	return ids, err == nil, err
}

// settleAccount records what a listing found, in the account's workspace's turn, and returns the
// report: found users, latching those this installation's revoked servers held and those made
// again under management's names, known keys IAM no longer has or still has, the IAM user IDs
// proven for rows that had none, and the extra access keys it confirmed deleted.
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
		k, ok := known[u.Name]
		if ok && !l.recreated[u.Name] {
			if id, proven := l.proven[u.Name]; proven {
				if _, err := q.RecordBackupStorageKeyUserID(ctx, db.RecordBackupStorageKeyUserIDParams{WorkspaceID: ws, ID: k.ID, IamUserID: iamUserID(id), AccessKeyID: k.AccessKeyID.String}); err != nil {
					return report, err
				}
			}
			// A user recorded revoked over an hour ago that IAM still lists is revoked again: the
			// user management made, moved off the path and back.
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
		// A user made again under one of management's names is never a peer's, whatever its tags.
		found.Recreated = ok
		found.Peer = !ok && isPeer(found.InstallationId, account.Peers)
		switch {
		case ok:
			// A user made again under one of management's names is revoked without asking,
			// whatever its tags say, as management's own user would have been: a key management
			// holds on it would be dead, its user deleted. Whoever made it holds the admin key.
			found.Revoking, report.Alert = true, true
			var err error
			switch k.State {
			case "active":
				_, err = q.LatchBackupStorageKey(ctx, db.LatchBackupStorageKeyParams{WorkspaceID: ws, ID: k.ID, LastError: fixedText("user_replaced")})
			case "revoked":
				_, err = q.RelatchRevokedBackupStorageKey(ctx, db.RelatchRevokedBackupStorageKeyParams{WorkspaceID: ws, ID: k.ID})
			}
			if err != nil {
				return report, err
			}
			latched = true
		case !found.Bounded:
			// A user without the boundary isn't confined to backups, whatever its tags say.
			report.Alert = true
		case found.InstallationId == l.installed.String() && revoked[found.ServerId]:
			tags, err := stablejson.Marshal(map[string]string{"astilba:installation": found.InstallationId, "astilba:server": found.ServerId})
			if err != nil {
				return report, err
			}
			if _, err = q.InsertFoundBackupStorageKey(ctx, db.InsertFoundBackupStorageKeyParams{ID: uuid.New(), WorkspaceID: ws, AccountID: account.ID, UserName: u.Name, FoundTags: tags, IamUserID: iamUserID(u.ID)}); err != nil {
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
