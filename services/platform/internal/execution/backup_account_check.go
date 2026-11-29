package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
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

// InsertOpts has a pass that keeps failing give up after ten tries, about five minutes of waiting
// between them, rather than River's twenty-five: while it waits to retry, a later request runs a
// pass of its own (see requestedStates), so more tries would only add passes.
func (accountCheckArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 10} }

type accountCheckWorker struct {
	river.WorkerDefaults[accountCheckArgs]
	service *Service
}

// A check lists a workspace's users and asks IAM about each one, which can take minutes.
func (w *accountCheckWorker) Timeout(*river.Job[accountCheckArgs]) time.Duration {
	return accountCheckPass + accountCheckLimit
}

const (
	accountCheckPass    = 5 * time.Minute  // no account check starts after this
	accountCheckLimit   = 3 * time.Minute  // one account's check
	accountCheckLease   = 10 * time.Minute // an unreported claim lapses, longer than the job's timeout
	accountCheckRelease = 30 * time.Second // giving a claim back
	accountUserLimit    = 1000             // users listed per account
)

// accountCheckManagement is recorded on an account whose check failed in management rather than
// at AWS. The job's log says why.
const accountCheckManagement = "management_failed"

var accountCheckPrincipal = secretbroker.System("backup-account-check")

func (w *accountCheckWorker) Work(ctx context.Context, job *river.Job[accountCheckArgs]) error {
	return runRequested(ctx, w.service, job, &keySweepNow, w.service.runAccountChecks)
}

// NextRetry has a pass that failed in management retried within a minute of its end: the accounts
// it released are due again, and an owner's request meanwhile runs a pass of its own (see
// requestedStates).
func (w *accountCheckWorker) NextRetry(job *river.Job[accountCheckArgs]) time.Time {
	return time.Now().Add(min(time.Duration(1)<<min(job.Attempt, 6)*time.Second, time.Minute))
}

// runAccountChecks checks the accounts whose checks are due, one at a time, until none is or the
// pass's time is up. An account whose check fails in management is left for the job's retry, so
// the others are still checked, and the pass fails once it has tried them.
func (s *Service) runAccountChecks(ctx context.Context) error {
	began := time.Now()
	tried := []uuid.UUID{}
	var failed error
	for time.Since(began) < accountCheckPass && ctx.Err() == nil {
		claimed, err := s.Store.Queries.ClaimDueBackupStorageAccountCheck(ctx, db.ClaimDueBackupStorageAccountCheckParams{LeaseSeconds: accountCheckLease.Seconds(), Tried: tried})
		if errors.Is(err, pgx.ErrNoRows) {
			break
		} else if err != nil {
			return errors.Join(failed, err)
		}
		tried = append(tried, claimed.ID)
		if err = s.checkAccount(ctx, claimed); err != nil {
			failed = errors.Join(failed, fmt.Errorf("account %s: %w", claimed.ID, err))
		}
	}
	return failed
}

// queueAccountCheck has the account check run now rather than at its next ten minutes.
func (s *Service) queueAccountCheck(ctx context.Context, tx pgx.Tx) error {
	return s.requestJob(ctx, tx, accountCheckArgs{}, &keySweepNow)
}

// queueAccountCheckAndKeySweep has both the account check and the key sweep run now, asked for
// together so that their slots are taken in the one order (see uniqueOrder).
func (s *Service) queueAccountCheckAndKeySweep(ctx context.Context, tx pgx.Tx) error {
	return s.requestJobs(ctx, tx, jobRequest{accountCheckArgs{}, &keySweepNow}, jobRequest{keySweepArgs{}, &keySweepNow})
}

// checkAccount checks a claimed account and records what it found. A provider failure is
// recorded on the account, which raises backup_account. A failure in management gives the claim
// back, recorded on the account too, and is returned; a check stopped with its job is asked for
// again and records nothing.
func (s *Service) checkAccount(ctx context.Context, claim db.ClaimDueBackupStorageAccountCheckRow) error {
	err := s.checkClaimed(ctx, claim.WorkspaceID, claim.ID, claim.CheckClaim)
	if err == nil {
		return nil
	}
	code := fixedText(accountCheckManagement)
	if ctx.Err() != nil {
		code = pgtype.Text{}
	}
	// A claim that can't be given back lapses (see accountCheckLease).
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountCheckRelease)
	defer cancel()
	return errors.Join(err, s.Store.WorkspaceWriteTransaction(release, claim.WorkspaceID, func(tx pgx.Tx) error {
		return db.New(tx).ReleaseBackupStorageAccountCheck(release, db.ReleaseBackupStorageAccountCheckParams{WorkspaceID: claim.WorkspaceID, ID: claim.ID, CheckClaim: claim.CheckClaim, CheckError: code})
	}))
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
	return s.Store.WorkspaceWriteTransaction(context.WithoutCancel(ctx), ws, func(tx pgx.Tx) error {
		q := db.New(tx)
		// The account is locked first, as the owner's changes to it lock it before asking for
		// jobs, and nothing is settled for a claim a later one replaced.
		if _, err := q.HoldBackupStorageAccountClaim(ctx, db.HoldBackupStorageAccountClaimParams{WorkspaceID: ws, ID: id, CheckClaim: claim}); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		code := pgtype.Text{}
		raw := account.Report
		if checkErr != nil {
			// A failed check keeps what the last one found, as it was written.
			code = fixedText(errorCode(checkErr))
			if len(raw) == 0 {
				raw = []byte("{}")
			}
		} else {
			report, err := s.settleAccount(ctx, tx, account, result)
			if err != nil {
				return err
			}
			if raw, err = stablejson.Marshal(report); err != nil {
				return err
			}
		}
		return q.RecordBackupStorageAccountCheck(ctx, db.RecordBackupStorageAccountCheckParams{WorkspaceID: ws, ID: id, Generation: account.Generation, CheckClaim: claim, CheckError: code, Report: raw})
	})
}

// providerFailure says whether a check failed at AWS, which is recorded on the account, rather than
// in management, which the job reports.
func providerFailure(err error) bool {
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
	extra     int
	missing   map[string]bool // known active users that IAM confirmed gone
	// found are the access keys of each user with the boundary that management has no row for,
	// which an acknowledgement of a peer's user covers.
	found map[string][]string
}

func (s *Service) listAccount(ctx context.Context, account db.BackupStorageAccountRow) (accountListing, error) {
	ws := account.WorkspaceID
	l := accountListing{began: time.Now(), missing: map[string]bool{}, found: map[string][]string{}}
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
		ids, err := s.AWS.AccessKeys(ctx, admin, k.UserName)
		if err != nil {
			return l, err
		}
		for _, other := range ids {
			if other == k.AccessKeyID.String {
				continue
			}
			if err = s.AWS.DeleteAccessKey(ctx, admin, k.UserName, other); err != nil {
				return l, err
			}
			l.extra++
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
		ids, err := s.AWS.AccessKeys(ctx, admin, u.Name)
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
		slices.Sort(ids)
		l.found[u.Name] = ids
	}
	l.users = slices.DeleteFunc(l.users, func(u awskeys.User) bool { return gone[u.Name] })
	return l, nil
}

// settleAccount records what a listing found, in the account's workspace's turn, and returns the
// report: found users, latching those this installation's revoked servers held, and known keys
// IAM no longer has or still has.
func (s *Service) settleAccount(ctx context.Context, tx pgx.Tx, account db.BackupStorageAccountRow, l accountListing) (accountReport, error) {
	ws, q := account.WorkspaceID, db.New(tx)
	report := accountReport{Found: []api.BackupStorageFoundUser{}, ExtraKeysDeleted: l.extra, Alert: l.extra > 0}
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
