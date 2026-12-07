package integration

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys/awsfake"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
)

// A check uses the account's admin credential at AWS and can delete access keys, so asking for one
// needs the owner's identity confirmed recently, as the account's other changes do.
func TestCheckNowNeedsRecentAuthentication(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	later := time.Now().Add(16 * time.Minute)
	k.f.auth.Now = func() time.Time { return later }
	r := <-k.b.send("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil)
	k.f.auth.Now = time.Now
	if r.status != http.StatusForbidden || errorCode(t, r.body) != "recent_auth_required" {
		t.Fatalf("a check asked for without recent authentication answered %d %s", r.status, r.body)
	}
	if storageAccountNow(t, k.b, k.base).Checking {
		t.Fatal("a refused request asked for a check")
	}
}

// However often checks are asked for, an account is checked at most once in the cooldown after
// its last report. A request within it is kept, shown as checking, and checked once the cooldown
// has passed. A pass with nothing to check calls AWS for nothing.
func TestCheckRequestsAreMergedWithinTheCooldown(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	k.f.execution.SetAccountCheckCooldown(time.Hour)
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	listings, identities := k.aws.Calls("ListUsers"), k.aws.Calls("GetCallerIdentity")
	for range 5 {
		k.b.call("POST", check, nil, 204, nil)
	}
	runJob(t, k.f, accountCheck{})
	runJob(t, k.f, accountCheck{})
	k.idle(t)
	if got := k.aws.Calls("ListUsers"); got != listings || k.aws.Calls("GetCallerIdentity") != identities {
		t.Fatalf("checks asked for within the cooldown listed the account %d times", got-listings)
	}
	if !storageAccountNow(t, k.b, k.base).Checking {
		t.Fatal("a check asked for within the cooldown isn't shown as waiting")
	}

	// Once the last report is older than the cooldown, the requests are answered by one check.
	k.exec(t, `UPDATE backup_storage_accounts SET reported_at=reported_at-interval '2 hours' WHERE id=$1`, k.account.Id)
	runJob(t, k.f, accountCheck{})
	k.idle(t)
	if got := k.aws.Calls("ListUsers"); got != listings+1 {
		t.Fatalf("the requests were answered by %d checks", got-listings)
	}
	if got := storageAccountNow(t, k.b, k.base); got.Checking || got.CheckError != nil {
		t.Fatalf("after the cooldown the account shows %+v", got)
	}

	// A report stamped a little later than now, as one is once the clock has stepped back a
	// little, still holds a request back, so a step can't let a check through early.
	k.exec(t, `UPDATE backup_storage_accounts SET reported_at=clock_timestamp()+interval '5 seconds' WHERE id=$1`, k.account.Id)
	k.b.call("POST", check, nil, 204, nil)
	runJob(t, k.f, accountCheck{})
	k.idle(t)
	if got := k.aws.Calls("ListUsers"); got != listings+1 {
		t.Fatalf("a request after a small step back was checked at once, %d checks", got-listings-1)
	}
	// One stamped further ahead than the cooldown, after a larger step, doesn't hold it back
	// until the clock catches up.
	k.exec(t, `UPDATE backup_storage_accounts SET reported_at=clock_timestamp()+interval '2 hours' WHERE id=$1`, k.account.Id)
	runJob(t, k.f, accountCheck{})
	waitFor(t, "a request after the clock stepped back far wasn't checked", 30*time.Second, func() bool {
		return k.aws.Calls("ListUsers") == listings+2
	})
}

// Each workspace with a check due has one before any has a second. A workspace that keeps asking
// for checks, however slow its accounts are to check, is checked after another workspace whose
// daily check is due, once it has had its turn, rather than ahead of it every time.
func TestAWorkspaceAskingForChecksWaitsItsTurn(t *testing.T) {
	k := newKeysFixture(t)
	other := k.b.createWorkspaceWithoutMFARequirement("Second").Id
	otherBase := "/api/v1/workspaces/" + other.String()
	admin := k.aws.AddAdmin(awsfake.Admin{Name: "second-workspace-admin", Path: "/", Within: awskeys.Path(other.String()), Boundary: k.boundary})
	var second api.BackupStorageAccount
	k.b.call("POST", otherBase+"/backup-storage-accounts", map[string]any{"name": "Backups", "accessKeyId": admin.AccessKeyID, "secretAccessKey": admin.SecretAccessKey, "boundary": k.boundary, "keyRotationDays": 90}, 201, &second)
	storageAccount(t, k.b, otherBase)
	k.idle(t)
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	// The first workspace has just had its turn.
	k.b.call("POST", check, nil, 204, nil)
	storageAccount(t, k.b, k.base)
	k.idle(t)

	// The second workspace's daily check comes due as the first asks again. Its account was
	// asked for, which a pass took first whatever the workspace's turn. The turns are set rather
	// than left to the clock, which can step back between the two.
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '2 days' WHERE id=$1`, second.Id)
	k.exec(t, `UPDATE backup_account_check_turns SET served_at=now()-CASE WHEN workspace_id=$1 THEN interval '1 hour' ELSE interval '1 minute' END WHERE workspace_id IN ($1,$2)`, other, k.ws)
	before := len(k.aws.Callers("ListUsers"))
	k.b.call("POST", check, nil, 204, nil)
	waitFor(t, "both accounts weren't checked", 30*time.Second, func() bool { return len(k.aws.Callers("ListUsers")) >= before+2 })
	if order := k.aws.Callers("ListUsers")[before:]; order[0] != "second-workspace-admin" || order[1] != "astilba-admin" {
		t.Fatalf("the accounts were checked in the order %v", order)
	}
}

// A workspace whose owner asks for a check of every account it has, again and again, holds up
// another workspace's due checks by at most one of its own each: a claim serves the workspace whose
// turn came longest ago, and the asking workspace has had one since the other's last daily check.
// So asking for checks can't keep a check that deletes unmanaged access keys from running for
// another tenant (PLAT-675).
func TestChecksAskedForAgainAndAgainDontHoldBackAnotherWorkspacesDueChecks(t *testing.T) {
	k := newKeysFixture(t)
	other := k.b.createWorkspaceWithoutMFARequirement("Second").Id
	add := func(ws uuid.UUID, admin, awsAccount string) uuid.UUID {
		t.Helper()
		boundary := k.aws.AddPolicyIn(awsAccount, "astilba-backup-boundary", managedBoundary)
		key := k.aws.AddAdmin(awsfake.Admin{Name: admin, Path: "/", Account: awsAccount, Within: awskeys.Path(ws.String()), Boundary: boundary})
		var a api.BackupStorageAccount
		k.b.call("POST", "/api/v1/workspaces/"+ws.String()+"/backup-storage-accounts", map[string]any{"name": admin, "accessKeyId": key.AccessKeyID, "secretAccessKey": key.SecretAccessKey, "boundary": boundary, "keyRotationDays": 90}, 201, &a)
		return a.Id
	}
	add(k.ws, "asking-two", "000000000102")
	add(k.ws, "asking-three", "000000000103")
	due := []uuid.UUID{add(other, "due-one", "000000000201"), add(other, "due-two", "000000000202")}
	ctx := context.Background()
	waitFor(t, "the new accounts weren't checked", 30*time.Second, func() bool {
		var unreported int
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_storage_accounts WHERE checked_at IS NULL OR reported_claim < check_claim`).Scan(&unreported); err != nil {
			t.Fatal(err)
		}
		return unreported == 0
	})
	k.idle(t)

	// While any account is listed, the first workspace asks for all of its own again, so each claim
	// finds them asked for, as they would be if their owner kept pressing Check now. Then the second
	// workspace's daily checks come due, a day after its last turn; the periodic pass may check
	// them from then on, so every listing from here is counted.
	var asking atomic.Bool
	asking.Store(true)
	t.Cleanup(func() { k.aws.Before(nil) })
	k.aws.Before(func(action string) {
		if action != "ListUsers" || !asking.Load() {
			return
		}
		if _, err := k.f.st.Pool.Exec(ctx, `UPDATE backup_storage_accounts SET checked_at=NULL WHERE workspace_id=$1`, k.ws); err != nil {
			t.Error(err)
		}
	})
	before := len(k.aws.Callers("ListUsers"))
	k.exec(t, `UPDATE backup_account_check_turns SET served_at=now()-interval '1 day' WHERE workspace_id=$1`, other)
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '2 days' WHERE id=ANY($1)`, due)
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	dueChecks := func() []int {
		var at []int
		for i, admin := range k.aws.Callers("ListUsers")[before:] {
			if strings.HasPrefix(admin, "due-") {
				at = append(at, i)
			}
		}
		return at
	}
	waitFor(t, "the due accounts weren't checked", 60*time.Second, func() bool { return len(dueChecks()) == len(due) })
	asking.Store(false)
	k.idle(t)
	// The due accounts' checks are the first and third, or the second and fourth: one of the
	// asking workspace's at most before each.
	at := dueChecks()
	for n, i := range at {
		if i > 2*n+1 {
			t.Fatalf("the accounts were checked in the order %v", k.aws.Callers("ListUsers")[before:])
		}
	}
}

// An extra access key a check deletes is shown being deleted, and alerts, even when that check then
// fails at AWS, or is overtaken by a newer check, and so records nothing it found. The next check
// confirms it gone and reports it, and the one after shows none.
func TestAKeyACheckDeletedIsReportedThoughTheCheckDoesnt(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	path := awskeys.Path(k.ws.String())
	// A user the check asks about after the deletions.
	k.aws.CreateUser("astilba-"+uuid.NewString(), path, k.boundary, map[string]string{"astilba:installation": uuid.NewString()}, "")
	k.exec(t, `UPDATE backup_storage_keys SET activated_at=now() - interval '2 hours' WHERE id=$1`, d.Keys[0].Id)
	user := d.Keys[0].UserName
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	t.Cleanup(func() { k.aws.Before(nil) })

	cases := []struct {
		name  string
		after func()
		code  string
	}{
		// AWS fails every attempt at the next call, so the check records a provider failure.
		{"failed", func() { k.aws.Fail("ListAccessKeys", "ServiceFailure", "ServiceFailure", "ServiceFailure") }, "unavailable"},
		// A newer claim replaces this one, which then records nothing.
		{"overtaken", func() {
			k.exec(t, `UPDATE backup_storage_accounts SET check_claim=check_claim+1 WHERE id=$1`, k.account.Id)
		}, ""},
	}
	for _, c := range cases {
		k.aws.IssueKey(user)
		var once sync.Once
		k.aws.Before(func(action string) {
			if action == "DeleteAccessKey" {
				once.Do(c.after)
			}
		})
		k.b.call("POST", check, nil, 204, nil)
		var got api.BackupStorageAccount
		waitFor(t, c.name+": the deletion wasn't shown", 30*time.Second, func() bool {
			got = storageAccountNow(t, k.b, k.base)
			return got.ExtraKeysPending == 1
		})
		k.idle(t)
		k.aws.Before(nil)
		if keys := k.aws.Keys(user); len(keys) != 1 {
			t.Fatalf("%s: the user has keys %v", c.name, keys)
		}
		if c.code != "" {
			got = storageAccount(t, k.b, k.base)
			if got.CheckError == nil || *got.CheckError != c.code || got.ExtraKeysPending != 1 || got.ExtraKeysDeleted != 0 {
				t.Fatalf("%s: the account shows %+v", c.name, got)
			}
		}
		alertSweep(t, k.f, k.ws)
		if !accountAlerting(t, k.b, k.base, k.account.Id) {
			t.Fatalf("%s: a deletion no report carried raised no alert", c.name)
		}
		// The next check reports the deletion, and the one after it none.
		k.b.call("POST", check, nil, 204, nil)
		if got = storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
			t.Fatalf("%s: the next report shows %+v", c.name, got)
		}
		k.b.call("POST", check, nil, 204, nil)
		if got = storageAccount(t, k.b, k.base); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 {
			t.Fatalf("%s: the report after shows %+v", c.name, got)
		}
		k.idle(t)
	}
}

// The deletions counted while checks report are each carried by exactly one report or still
// counted: a report takes off the count what it read while it held the account, so one counted
// meanwhile waits for it and is left for the next.
func TestDeletionCountsSurviveOverlappingReports(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	ctx := context.Background()
	if err := k.f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	id := k.account.Id
	var generation int64
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT generation FROM backup_storage_accounts WHERE id=$1`, id).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	const counters, each = 4, 50
	var counted sync.WaitGroup
	failures := make(chan error, counters+1)
	// The check counts without the workspace's write lock, as these do, so a count can be made
	// while a report holds the account; only the account row's lock orders them, making it wait
	// for the record, and the test shows the queries themselves keep every count.
	for c := range counters {
		counted.Go(func() {
			for i := range each {
				key := fmt.Sprintf("astilba-test/AKIATEST%d-%d", c, i)
				if err := pgx.BeginFunc(ctx, k.f.st.Pool, func(tx pgx.Tx) error {
					return db.New(tx).CountBackupStorageAccountDeletedKeys(ctx, db.CountBackupStorageAccountDeletedKeysParams{WorkspaceID: k.ws, ID: id, Keys: []string{key}})
				}); err != nil {
					failures <- err
					return
				}
			}
		})
	}
	var carried atomic.Int64
	stop := make(chan struct{})
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		for {
			select {
			case <-stop:
				return
			default:
			}
			var claim int64
			if err := k.f.st.Pool.QueryRow(ctx, `UPDATE backup_storage_accounts SET checked_at=clock_timestamp(),check_claim=check_claim+1 WHERE id=$1 RETURNING check_claim`, id).Scan(&claim); err != nil {
				failures <- err
				return
			}
			if err := k.f.st.WorkspaceWriteTransaction(ctx, k.ws, func(tx pgx.Tx) error {
				q := db.New(tx)
				deleted, err := q.HoldBackupStorageAccountClaim(ctx, db.HoldBackupStorageAccountClaimParams{WorkspaceID: k.ws, ID: id, CheckClaim: claim})
				if err != nil {
					return err
				}
				// Counts that commit after the hold wait for the record.
				time.Sleep(time.Millisecond)
				if err = q.RecordBackupStorageAccountCheck(ctx, db.RecordBackupStorageAccountCheckParams{WorkspaceID: k.ws, ID: id, Generation: generation, CheckClaim: claim, Report: []byte("{}"), Carried: deleted}); err != nil {
					return err
				}
				carried.Add(int64(len(deleted)))
				return nil
			}); err != nil {
				failures <- err
				return
			}
		}
	}()
	counted.Wait()
	close(stop)
	<-reported
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	var left int64
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT cardinality(deleting_keys) FROM backup_storage_accounts WHERE id=$1`, id).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if carried.Load() == 0 || carried.Load()+left != counters*each {
		t.Fatalf("reports carried %d deletions and %d are still counted, of %d", carried.Load(), left, counters*each)
	}
}

// A check counts an extra access key before deleting it. One whose count can't be written isn't
// deleted, so no deletion goes unseen, and the check fails in management, as it did; one AWS
// refuses to delete isn't left counted. One whose deletion failed otherwise, and may have been
// made, stays shown being deleted, and the account is due again a minute on rather than a day;
// the check that deletes it reports it once.
func TestAKeyIsCountedBeforeACheckDeletesIt(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	k.exec(t, `UPDATE backup_storage_keys SET activated_at=now() - interval '2 hours' WHERE id=$1`, d.Keys[0].Id)
	user := d.Keys[0].UserName
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	k.aws.IssueKey(user)

	k.exec(t, `CREATE FUNCTION refuse_count() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'refused'; END$$`)
	k.exec(t, `CREATE TRIGGER refuse_count BEFORE UPDATE OF deleting_keys ON backup_storage_accounts FOR EACH ROW EXECUTE FUNCTION refuse_count()`)
	deletes := k.aws.Calls("DeleteAccessKey")
	k.b.call("POST", check, nil, 204, nil)
	got := storageAccount(t, k.b, k.base)
	if got.CheckError == nil || *got.CheckError != "management_failed" || got.ExtraKeysPending != 0 {
		t.Fatalf("a check that couldn't count shows %+v", got)
	}
	if k.aws.Calls("DeleteAccessKey") != deletes || len(k.aws.Keys(user)) != 2 {
		t.Fatalf("a key whose count couldn't be written was deleted; the user has %v", k.aws.Keys(user))
	}
	k.exec(t, `DROP TRIGGER refuse_count ON backup_storage_accounts`)

	k.aws.Fail("DeleteAccessKey", "AccessDenied")
	k.b.call("POST", check, nil, 204, nil)
	if got = storageAccount(t, k.b, k.base); got.CheckError == nil || *got.CheckError != "access_denied" || got.ExtraKeysPending != 0 || len(k.aws.Keys(user)) != 2 {
		t.Fatalf("a deletion AWS refused shows %+v, the user has %v", got, k.aws.Keys(user))
	}
	k.aws.Fail("DeleteAccessKey", "ServiceFailure", "ServiceFailure", "ServiceFailure")
	k.b.call("POST", check, nil, 204, nil)
	if got = storageAccount(t, k.b, k.base); got.CheckError == nil || *got.CheckError != "unavailable" || got.ExtraKeysPending != 1 || got.ExtraKeysDeleted != 0 || len(k.aws.Keys(user)) != 2 {
		t.Fatalf("a deletion AWS failed shows %+v, the user has %v", got, k.aws.Keys(user))
	}
	var soon bool
	var failures int
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT checked_at BETWEEN now() - interval '1 day' AND now() - interval '1 day' + interval '2 minutes', check_failures
		FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&soon, &failures); err != nil {
		t.Fatal(err)
	}
	if !soon || failures != 1 {
		t.Fatalf("a check that failed while deleting a key isn't due again soon (%v, failures %d)", soon, failures)
	}
	k.b.call("POST", check, nil, 204, nil)
	if got = storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 || len(k.aws.Keys(user)) != 1 {
		t.Fatalf("the check that deleted the key shows %+v, the user has %v", got, k.aws.Keys(user))
	}
}

// A key being deleted is reported deleted only by a check that confirmed it gone. One on a user
// moved off the workspace's path, which the admin key can't reach, stays shown being deleted, and
// alerts, however the check ends; once the user is back, a check deletes it, or finds it gone with
// its user, and reports it once.
func TestAKeyBeingDeletedIsReportedOnceConfirmedGone(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	k.exec(t, `UPDATE backup_storage_keys SET activated_at=now() - interval '2 hours' WHERE id=$1`, d.Keys[0].Id)
	user := d.Keys[0].UserName
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	// A check that set out to delete the key and failed before confirming it gone.
	extra := k.aws.IssueKey(user)
	k.exec(t, `UPDATE backup_storage_accounts SET deleting_keys=ARRAY[$2] WHERE id=$1`, k.account.Id, user+"/"+extra.AccessKeyID)
	k.aws.MoveUser(user, "/elsewhere/")
	k.b.call("POST", check, nil, 204, nil)
	k.idle(t)
	got := storageAccount(t, k.b, k.base)
	if got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 1 || !slices.Contains(k.aws.Keys(user), extra.AccessKeyID) {
		t.Fatalf("a key on a user moved off the path shows %+v, the user has %v", got, k.aws.Keys(user))
	}
	alertSweep(t, k.f, k.ws)
	if !accountAlerting(t, k.b, k.base, k.account.Id) {
		t.Fatal("a key being deleted raised no alert")
	}
	k.aws.MoveUser(user, awskeys.Path(k.ws.String()))
	k.b.call("POST", check, nil, 204, nil)
	k.idle(t)
	if got = storageAccount(t, k.b, k.base); got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 || slices.Contains(k.aws.Keys(user), extra.AccessKeyID) {
		t.Fatalf("a key whose user is back shows %+v, the user has %v", got, k.aws.Keys(user))
	}
}

// A claim the previous release made has no lapse time, and that release lapsed an unreported one
// once its lease had passed. Once management starts, such a claim, left by a check that died with
// that release, lapses the same way rather than a day on.
func TestAPreviousReleasesUnreportedClaimLapsesAfterItsLease(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	ctx := context.Background()
	restart := func(claimed string) {
		t.Helper()
		if err := k.f.execution.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		k.exec(t, `UPDATE backup_storage_accounts SET check_claim=check_claim+1,checked_at=now()-$2::interval,lapses_at=NULL WHERE id=$1`, k.account.Id, claimed)
		if err := k.f.execution.Start(ctx); err != nil {
			t.Fatal(err)
		}
		runJob(t, k.f, accountCheck{})
		k.idle(t)
	}
	listings := k.aws.Calls("ListUsers")
	restart("1 minute")
	if got := k.aws.Calls("ListUsers"); got != listings {
		t.Fatalf("a claim within its lease was checked again, %d times", got-listings)
	}
	if !storageAccountNow(t, k.b, k.base).Checking {
		t.Fatal("a claim within its lease isn't shown as checking")
	}
	restart("11 minutes")
	if got := k.aws.Calls("ListUsers"); got != listings+1 {
		t.Fatalf("a claim past its lease was checked %d times", got-listings)
	}
	if got := storageAccount(t, k.b, k.base); got.Checking || got.CheckError != nil {
		t.Fatalf("after its lapse the account shows %+v", got)
	}
}

// dnsJob is a server's DNS job by its River kind and arguments, as revocation asks for it.
type dnsJob struct {
	Server     uuid.UUID `json:"server"`
	Generation int64     `json:"generation"`
	Controller int64     `json:"controller"`
}

func (dnsJob) Kind() string { return "platform_dns_v1" }

// Revoking a server asks for its DNS removal and the key sweep in one batch, so their slots are
// taken in the one order every batch takes them in (uniqueOrder). Waiting for a transaction that
// holds the earlier slot, it holds neither, rather than holding the later one against it.
func TestRevokingAServerAsksForItsJobsTogether(t *testing.T) {
	k := newKeysFixture(t)
	k.f.st.ApplicationDomain = "apps.example.test"
	newDNSZone(t, k.f)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	server := dnsServer{f: k.f, b: k.b, ws: k.ws, id: k.first.server, path: k.base + "/servers/" + k.first.server.String()}
	ctx := context.Background()
	q := k.f.execution.Queue
	key := func(job river.JobArgs) string {
		t.Helper()
		probe, err := k.f.st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Rollback(ctx)
		inserted, err := q.InsertManyTx(ctx, probe, []river.InsertManyParams{{Args: job, InsertOpts: uniqueNow}})
		if err != nil {
			t.Fatal(err)
		}
		return string(inserted[0].Job.UniqueKey)
	}
	sweep := key(keySweep{})
	// The revocation's DNS job is for the domain's next generation. Only one whose slot comes
	// after the sweep's tells the two orders apart, so the domain is configured until it does.
	var removal dnsJob
	for i := range 32 {
		var profile api.ServerDomain
		server.b.call("GET", server.path+"/domain", nil, 200, &profile)
		server.b.call("PUT", server.path+"/domain", api.ConfigureServerDomain{BaseGeneration: profile.Generation, Ipv4: fmt.Sprintf("198.51.100.%d", 10+i), Ipv6: "2001:db8::20"}, 200, &profile)
		server.waitState(t, "applied")
		removal = dnsJob{Server: server.id, Generation: profile.Generation + 1}
		if key(removal) > sweep {
			break
		}
		removal = dnsJob{}
	}
	if removal.Generation == 0 {
		t.Fatal("no generation's DNS job came after the sweep")
	}
	k.idle(t)

	holder, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	var pid int32
	if err = holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err = q.InsertTx(ctx, holder, keySweep{}, uniqueNow); err != nil {
		t.Fatal(err)
	}
	revoked := k.b.send("POST", server.path+"/revoke", nil)
	waitFor(t, "the revocation didn't wait for the held sweep", 30*time.Second, func() bool {
		var n int
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	})
	// While it waits, the DNS job's slot is free: asking for it doesn't wait.
	probe, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = probe.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	_, err = q.InsertTx(ctx, probe, removal, uniqueNow)
	probe.Rollback(ctx)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		t.Fatal("the revocation held the DNS job's slot while waiting for the sweep's")
	} else if err != nil {
		t.Fatal(err)
	}
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-revoked; r.status != 204 {
		t.Fatalf("the revocation answered %d %s", r.status, r.body)
	}
	var jobs int
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind=$1 AND args @> $2::jsonb`, removal.Kind(), mustJSON(t, removal)).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("the revocation asked for %d DNS jobs: %v", jobs, err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := stablejson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// explaining runs a generated query's statement under EXPLAIN in tx, keeping the plan, rather than
// the statement itself. Its row answers as if nothing matched.
type explaining struct {
	pgx.Tx
	plan []byte
}

func (e *explaining) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	// sqlc starts the statement with a comment naming it, which ends at the first line.
	err := e.Tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)\n"+sql, args...).Scan(&e.plan)
	return noRow{err}
}

type noRow struct{ err error }

func (r noRow) Scan(...any) error {
	if r.err != nil {
		return r.err
	}
	return pgx.ErrNoRows
}

// The account check claims every minute, so a claim with nothing due reads the index on
// checked_at and a few pages, however many accounts there are, rather than every account.
func TestAClaimWithNothingDueReadsFewAccounts(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	ctx := context.Background()
	if err := k.f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	k.exec(t, `INSERT INTO backup_storage_accounts(id,workspace_id,name,aws_account,admin_arn,boundary,encrypted_credential,checked_at,reported_at)
		SELECT gen_random_uuid(),$1,'Seeded',lpad(i::text,12,'0'),'arn:aws:iam::000000000000:user/seeded','',''::bytea,now()-interval '1 hour',now()-interval '1 hour'
		FROM generate_series(1,5000) i`, k.ws)
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now(),reported_at=now() WHERE id=$1`, k.account.Id)
	k.exec(t, `ANALYZE backup_storage_accounts`)
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	e := &explaining{Tx: tx}
	if _, err = db.New(e).ClaimDueBackupStorageAccountCheck(ctx, db.ClaimDueBackupStorageAccountCheckParams{LeaseSeconds: 600, CooldownSeconds: 60, Tried: []uuid.UUID{}}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	type node struct {
		Type     string `json:"Node Type"`
		Relation string `json:"Relation Name"`
		Index    string `json:"Index Name"`
		Hit      int    `json:"Shared Hit Blocks"`
		Read     int    `json:"Shared Read Blocks"`
		Plans    []node `json:"Plans"`
	}
	var plans []struct {
		Plan node `json:"Plan"`
	}
	if err = json.Unmarshal(e.plan, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("the plan %s: %v", e.plan, err)
	}
	indexed := false
	var walk func(n node)
	walk = func(n node) {
		if n.Relation == "backup_storage_accounts" && n.Type == "Seq Scan" {
			t.Errorf("the claim reads every account: %s", e.plan)
		}
		indexed = indexed || n.Index == "backup_storage_accounts_check_due"
		for _, c := range n.Plans {
			walk(c)
		}
	}
	walk(plans[0].Plan)
	if pages := plans[0].Plan.Hit + plans[0].Plan.Read; !indexed || pages > 50 {
		t.Fatalf("the claim read %d pages, by the index %v: %s", pages, indexed, e.plan)
	} else {
		t.Logf("with %d accounts and none due, the claim read %d pages", 5001, pages)
	}
}

// A user moved off the path keeps its keys, and a key being deleted on it stays shown; once the
// owner deletes the user, its revocation is recorded and the next check confirms every such key
// gone, asking IAM about the user once.
func TestAKeyOnAMovedUserIsReportedOnceTheUserIsDeleted(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user := d.Keys[0].UserName
	first, second := k.aws.IssueKey(user), k.aws.IssueKey(user)
	k.exec(t, `UPDATE backup_storage_accounts SET deleting_keys=ARRAY[$2,$3] WHERE id=$1`, k.account.Id, user+"/"+first.AccessKeyID, user+"/"+second.AccessKeyID)
	k.aws.MoveUser(user, "/elsewhere/")
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	k.idle(t)
	if got := storageAccount(t, k.b, k.base); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 2 || len(k.aws.Keys(user)) != 3 {
		t.Fatalf("keys on a user moved off the path show %+v, the user has %v", got, k.aws.Keys(user))
	}
	// A revocation that fails while the user is moved, its key still working, asks for no check,
	// so one that keeps failing doesn't hold the account to the check's cooldown.
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/"+d.Keys[0].Id.String()+"/revoke", nil, 204, nil)
	k.idle(t)
	if s, e := k.keyState(t, d.Keys[0].Id); s != "revoking" || e != "moved_off_path" {
		t.Fatalf("the moved user's key is %s (%s)", s, e)
	}
	var requested bool
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT checked_at IS NULL FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&requested); err != nil || requested {
		t.Fatalf("a failed revocation asked for a check (%v)", err)
	}
	k.aws.DeleteUser(user)
	// The revocation, which makes no GetUser call, is recorded once the user is gone, and asks
	// for the check that confirms the keys being deleted on its user.
	asked := k.aws.Calls("GetUser")
	k.revoked(t, d.Keys[0].Id)
	k.idle(t)
	if got := storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 2 || got.ExtraKeysPending != 0 {
		t.Fatalf("keys on a deleted user show %+v", got)
	}
	asked = k.aws.Calls("GetUser") - asked
	// The same check with no key being deleted asks about every other user.
	others := k.aws.Calls("GetUser")
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	k.idle(t)
	if asked -= k.aws.Calls("GetUser") - others; asked != 1 {
		t.Fatalf("the check asked IAM about the deleted user %d times", asked)
	}
}

// A revocation that deletes its user's access keys, or finds the user gone, deletes any key a
// check is deleting on it too, and asks for a check, which confirms that key gone, whichever way
// IAM then answers for the user, and reports it once.
func TestAKeyBeingDeletedIsReportedOnceItsUsersRevocationDeletesIt(t *testing.T) {
	for _, report := range []bool{false, true} {
		t.Run(fmt.Sprintf("NoSuchEntity=%v", report), func(t *testing.T) {
			k := newKeysFixture(t)
			k.aws.ReportMissingUsers(report)
			var d api.BackupDestination
			k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
			k.idle(t)
			user := d.Keys[0].UserName
			extra := k.aws.IssueKey(user)
			k.exec(t, `UPDATE backup_storage_accounts SET deleting_keys=ARRAY[$2] WHERE id=$1`, k.account.Id, user+"/"+extra.AccessKeyID)
			k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/"+d.Keys[0].Id.String()+"/revoke", nil, 204, nil)
			k.revoked(t, d.Keys[0].Id)
			k.idle(t)
			if got := storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
				t.Fatalf("a key whose user was revoked shows %+v", got)
			}
			k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
			k.idle(t)
			if got := storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 {
				t.Fatalf("the check after shows %+v", got)
			}
		})
	}
}

// revoked waits for a key whose revocation was asked for to be recorded revoked.
func (k *keysFixture) revoked(t *testing.T, id uuid.UUID) {
	t.Helper()
	k.idle(t)
	for range 3 {
		if s, _ := k.keyState(t, id); s == "revoked" {
			return
		}
		k.exec(t, `UPDATE backup_storage_keys SET next_attempt_at=now() WHERE id=$1`, id)
		k.run(t, keySweep{})
	}
	s, e := k.keyState(t, id)
	t.Fatalf("the key is %s (%s), not revoked", s, e)
}

// A check deletes the keys being deleted before it lists the account's users, so one that fails
// later, as one that runs out of time listing a large account would, still deletes them; it
// reports nothing, so they stay shown until a check that completes confirms them gone.
func TestAKeyBeingDeletedIsDeletedBeforeTheListing(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user := d.Keys[0].UserName
	check := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/check"
	extra := k.aws.IssueKey(user)
	k.exec(t, `UPDATE backup_storage_accounts SET deleting_keys=ARRAY[$2] WHERE id=$1`, k.account.Id, user+"/"+extra.AccessKeyID)
	k.aws.Fail("ListUsers", "ServiceFailure", "ServiceFailure", "ServiceFailure")
	k.b.call("POST", check, nil, 204, nil)
	k.idle(t)
	got := storageAccount(t, k.b, k.base)
	if got.CheckError == nil || *got.CheckError != "unavailable" || got.ExtraKeysPending != 1 || slices.Contains(k.aws.Keys(user), extra.AccessKeyID) {
		t.Fatalf("a check that failed listing shows %+v, the user has %v", got, k.aws.Keys(user))
	}
	k.b.call("POST", check, nil, 204, nil)
	if got = storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
		t.Fatalf("the check that completed shows %+v", got)
	}
}
