package integration

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys/awsfake"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// accountCheck queues the account check by its River kind.
type accountCheck struct{}

func (accountCheck) Kind() string { return "platform_backup_account_check_v1" }

// uniqueNow is how management inserts the key sweep and the account check.
var uniqueNow = &river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled, rivertype.JobStateRetryable}}}

// River holds a unique job's slot from its insert until the transaction ends. A transaction that
// asks for the account check and the key sweep together, as River's periodic enqueuer does when
// both are due, takes them in their unique keys' order whatever order it gives, so it waits for a
// transaction holding the first rather than holding the second against it.
func TestUniqueJobsAskedForTogetherTakeTheirSlotsInOneOrder(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	q := k.f.execution.Queue
	probe, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	both := []river.InsertManyParams{{Args: accountCheck{}, InsertOpts: uniqueNow}, {Args: keySweep{}, InsertOpts: uniqueNow}}
	keys, err := q.InsertManyTx(ctx, probe, both)
	probe.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, second := both[0], both[1]
	if string(keys[1].Job.UniqueKey) < string(keys[0].Job.UniqueKey) {
		first, second = second, first
	}
	for _, batch := range [][]river.InsertManyParams{{second, first}, {first, second}} {
		holder, err := k.f.st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var pid int32
		if err = holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err = q.InsertTx(ctx, holder, first.Args, first.InsertOpts); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			tx, err := k.f.st.Pool.Begin(ctx)
			if err == nil {
				if _, err = q.InsertManyTx(ctx, tx, batch); err == nil {
					err = tx.Commit(ctx)
				}
				tx.Rollback(ctx)
			}
			done <- err
		}()
		waitFor(t, "the batch didn't wait for the held slot", 10*time.Second, func() bool {
			var n int
			if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n > 0
		})
		// A batch that had taken the second slot first would now deadlock with the holder.
		if _, err = q.InsertTx(ctx, holder, second.Args, second.InsertOpts); err != nil {
			t.Fatalf("the holder's second insert, against %s then %s: %v", batch[0].Args.Kind(), batch[1].Args.Kind(), err)
		}
		if err = holder.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatalf("the batch %s then %s: %v", batch[0].Args.Kind(), batch[1].Args.Kind(), err)
		}
		k.idle(t)
	}
}

// Replacing an account's credential and revoking a found user each ask for the account check and
// the key sweep. Owners doing both at once in two workspaces, while River's enqueuer inserts both
// jobs, all succeed: none deadlocks with another.
func TestOwnersAskingForTheCheckAndSweepAtOnceDontDeadlock(t *testing.T) {
	k := newKeysFixture(t)
	const rounds = 8
	other := k.b.createWorkspaceWithoutMFARequirement("Second").Id
	otherBase := "/api/v1/workspaces/" + other.String()
	otherPath := awskeys.Path(other.String())
	admin := k.aws.AddAdmin(awsfake.Admin{Name: "second-workspace-admin", Path: "/", Within: otherPath, Boundary: k.boundary})
	var account api.BackupStorageAccount
	k.b.call("POST", otherBase+"/backup-storage-accounts", map[string]any{"name": "Backups", "accessKeyId": admin.AccessKeyID, "secretAccessKey": admin.SecretAccessKey, "boundary": k.boundary, "keyRotationDays": 90}, 201, &account)
	strangers := []string{}
	for range rounds {
		name := "astilba-" + uuid.NewString()
		k.aws.CreateUser(name, otherPath, k.boundary, map[string]string{"astilba:installation": uuid.NewString()}, "")
		strangers = append(strangers, name)
	}
	k.b.call("POST", otherBase+"/backup-storage-accounts/"+account.Id.String()+"/check", nil, 204, nil)
	if got := storageAccount(t, k.b, otherBase); len(got.FoundUsers) != rounds {
		t.Fatalf("the second workspace's check found %+v", got.FoundUsers)
	}
	k.idle(t)

	ctx := context.Background()
	credential := k.base + "/backup-storage-accounts/" + k.account.Id.String() + "/credential"
	failures := make(chan string, 3*rounds)
	var wg sync.WaitGroup
	wg.Go(func() {
		generation := k.account.Generation
		for i := range rounds {
			key := k.aws.AddAdmin(awsfake.Admin{Name: fmt.Sprintf("replacement-%d", i), Path: "/", Within: awskeys.Path(k.ws.String()), Boundary: k.boundary})
			r := <-k.b.send("PUT", credential, api.BackupStorageCredentialRequest{AccessKeyId: &key.AccessKeyID, SecretAccessKey: &key.SecretAccessKey, Generation: generation})
			if r.status != 200 {
				failures <- fmt.Sprintf("replacing the credential answered %d %s", r.status, r.body)
				return
			}
			generation++
		}
	})
	wg.Go(func() {
		for _, name := range strangers {
			if r := <-k.b.send("POST", otherBase+"/backup-storage-accounts/"+account.Id.String()+"/found-users/"+name+"/revoke", nil); r.status != 204 {
				failures <- fmt.Sprintf("revoking a found user answered %d %s", r.status, r.body)
			}
		}
	})
	wg.Go(func() {
		for i := range 2 * rounds {
			batch := []river.InsertManyParams{{Args: keySweep{}, InsertOpts: uniqueNow}, {Args: accountCheck{}, InsertOpts: uniqueNow}}
			if i%2 == 1 {
				slices.Reverse(batch)
			}
			tx, err := k.f.st.Pool.Begin(ctx)
			if err == nil {
				if _, err = k.f.execution.Queue.InsertManyTx(ctx, tx, batch); err == nil {
					err = tx.Commit(ctx)
				}
				tx.Rollback(ctx)
			}
			if err != nil {
				failures <- fmt.Sprintf("an enqueuer's batch: %v", err)
			}
		}
	})
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Error(f)
	}
}

// A check that fails in management, here because the account's sealed credential can't be
// opened, shows why on the account rather than checking for ten minutes, and raises its alert.
// The pass still checks the other accounts, and ends without failing: the account is tried again
// a minute on, then, while it keeps failing, twice as long after each failure, up to an hour. A
// check asked for once management can open the credential again reports, and ends the run.
func TestACheckThatFailsInManagementIsShownAndBacksOff(t *testing.T) {
	k := newKeysFixture(t)
	// Another workspace's account, which the same pass checks.
	ws := k.b.createWorkspaceWithoutMFARequirement("Second").Id
	otherBase := "/api/v1/workspaces/" + ws.String()
	other := k.aws.AddAdmin(awsfake.Admin{Name: "second-workspace-admin", Path: "/", Within: awskeys.Path(ws.String()), Boundary: k.boundary})
	var second api.BackupStorageAccount
	k.b.call("POST", otherBase+"/backup-storage-accounts", map[string]any{"name": "Backups", "accessKeyId": other.AccessKeyID, "secretAccessKey": other.SecretAccessKey, "boundary": k.boundary, "keyRotationDays": 90}, 201, &second)
	k.idle(t)
	ctx := context.Background()
	var sealed []byte
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT encrypted_credential FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	broken := slices.Clone(sealed)
	broken[len(broken)-1] ^= 1
	k.exec(t, `UPDATE backup_storage_accounts SET encrypted_credential=$2 WHERE id=$1`, k.account.Id, broken)
	// The other account is due, behind the one asked for.
	var before time.Time
	if err := k.f.st.Pool.QueryRow(ctx, `UPDATE backup_storage_accounts SET checked_at=now()-interval '2 days' WHERE id=$1 RETURNING reported_at`, second.Id).Scan(&before); err != nil {
		t.Fatal(err)
	}
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	var job int64
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM river_job WHERE kind=$1 ORDER BY id DESC LIMIT 1`, accountCheck{}.Kind()).Scan(&job); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pass didn't end", 30*time.Second, func() bool {
		var state string
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state FROM river_job WHERE id=$1`, job).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state == "completed"
	})
	accounts := func() map[uuid.UUID]api.BackupStorageAccount {
		out := map[uuid.UUID]api.BackupStorageAccount{}
		for _, base := range []string{k.base, otherBase} {
			var list []api.BackupStorageAccount
			k.b.call("GET", base+"/backup-storage-accounts", nil, 200, &list)
			for _, a := range list {
				out[a.Id] = a
			}
		}
		return out
	}
	got := accounts()
	if failed := got[k.account.Id]; failed.Checking || failed.CheckError == nil || *failed.CheckError != "management_failed" {
		t.Fatalf("the failed check shows %+v", failed)
	}
	if checked := got[second.Id]; checked.Checking || checked.CheckError != nil || checked.CheckedAt == nil || !checked.CheckedAt.After(before) {
		t.Fatalf("the other account shows %+v", checked)
	}
	alertSweep(t, k.f, k.ws)
	if !accountAlerting(t, k.b, k.base, k.account.Id) {
		t.Fatal("a check that failed in management raised no alert")
	}
	// retry is how many checks in a row have failed, and how long until the account is due again.
	retry := func() (int, time.Duration) {
		t.Helper()
		var failures int
		var wait float64
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT check_failures,extract(epoch FROM checked_at + interval '1 day' - clock_timestamp()) FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&failures, &wait); err != nil {
			t.Fatal(err)
		}
		return failures, time.Duration(wait * float64(time.Second))
	}
	// The pass tried the failed account once, rather than again each time it was released.
	if failures, wait := retry(); failures != 1 || wait < 30*time.Second || wait > 65*time.Second {
		t.Fatalf("after one failure: %d failures, due in %s", failures, wait)
	}
	// Due again and failing again, it waits twice as long.
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=checked_at-interval '1 hour' WHERE id=$1`, k.account.Id)
	// Another pass, such as a periodic one, may claim the account first; the check's failure is
	// recorded once every pass has ended, whichever claimed it.
	k.run(t, accountCheck{})
	if failures, wait := retry(); failures != 2 || wait < 90*time.Second || wait > 125*time.Second {
		t.Fatalf("after two failures: %d failures, due in %s", failures, wait)
	}
	k.exec(t, `UPDATE backup_storage_accounts SET check_failures=20,checked_at=checked_at-interval '1 hour' WHERE id=$1`, k.account.Id)
	k.run(t, accountCheck{})
	if failures, wait := retry(); failures != 21 || wait < 55*time.Minute || wait > time.Hour+5*time.Second {
		t.Fatalf("after many failures: %d failures, due in %s", failures, wait)
	}

	// Once management can open the credential again, a check asked for reports, and the next
	// failure would be tried again a minute on.
	k.exec(t, `UPDATE backup_storage_accounts SET encrypted_credential=$2 WHERE id=$1`, k.account.Id, sealed)
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	waitFor(t, "the account asked for again wasn't checked", 30*time.Second, func() bool {
		a := accounts()[k.account.Id]
		return !a.Checking && a.CheckError == nil
	})
	if failures, _ := retry(); failures != 0 {
		t.Fatalf("a report left %d failures counted", failures)
	}
	alertSweep(t, k.f, k.ws)
	if accountAlerting(t, k.b, k.base, k.account.Id) {
		t.Fatal("a clean check left the alert firing")
	}
}

// accountAlerting says whether the storage account id's backup_account alert is firing.
func accountAlerting(t *testing.T, b *browser, base string, id uuid.UUID) bool {
	t.Helper()
	var inbox api.AlertInbox
	b.call("GET", base+"/alerts?view=all", nil, 200, &inbox)
	for _, a := range inbox.Alerts {
		if a.Kind == api.BackupAccount && a.ResourceId == id && a.State == api.AlertFiring {
			return true
		}
	}
	return false
}

// A claim that never reported, because its check died or couldn't give the claim back, lapses
// once the lease has passed, and a later pass checks the account. A younger one may be a check
// still running, so it is left alone.
func TestAnUnreportedClaimLapsesAfterItsLease(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	reported := func() time.Time {
		var at time.Time
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT reported_at FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '5 minutes',lapses_at=now()+interval '5 minutes',check_claim=check_claim+1 WHERE id=$1`, k.account.Id)
	young := reported()
	runJob(t, k.f, accountCheck{})
	if !reported().Equal(young) || !storageAccountNow(t, k.b, k.base).Checking {
		t.Fatal("a claim within its lease was taken from its check")
	}
	// Its last report is stamped later than the claim, as it is once the clock has stepped back.
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '11 minutes',lapses_at=now()-interval '1 minute',check_claim=check_claim+1,reported_at=now()+interval '1 hour' WHERE id=$1`, k.account.Id)
	lapsed := reported()
	// Another pass, such as a periodic one, may claim the account before this one, which then finds
	// nothing due and finishes while that check is still under way.
	waitFor(t, "a lapsed claim wasn't checked again", 30*time.Second, func() bool {
		runJob(t, k.f, accountCheck{})
		return !reported().Equal(lapsed)
	})
	if got := storageAccountNow(t, k.b, k.base); got.Checking || got.CheckError != nil {
		t.Fatalf("the account checked again shows %+v", got)
	}
}

// storageAccountNow is the one storage account of the workspace at base, as it is.
func storageAccountNow(t *testing.T, b *browser, base string) api.BackupStorageAccount {
	t.Helper()
	var list []api.BackupStorageAccount
	b.call("GET", base+"/backup-storage-accounts", nil, 200, &list)
	if len(list) != 1 {
		t.Fatalf("accounts %+v", list)
	}
	return list[0]
}

// A check that read IAM before a peer's user was made again under its name, and reports after a
// check asked for since, records nothing, even once the owner has asked for another. Its listing
// would show the old user, with the owner's acknowledgement of it, in place of the new one, which
// would then raise no alert.
func TestACheckOvertakenByANewerOneRecordsNothing(t *testing.T) {
	p := newPeerUsers(t)
	ctx := context.Background()
	tags := map[string]string{"astilba:installation": p.peer.String()}
	name, next := "astilba-a-"+uuid.NewString(), "astilba-z-"+uuid.NewString()
	p.aws.CreateUser(name, p.path, p.boundary, tags, "")
	p.aws.CreateUser(next, p.path, p.boundary, tags, "")
	old := found(t, p.check(t), name)
	p.acknowledge(t, old, 204)
	p.idle(t)

	// The first check stalls once it has read the user and its keys, asking for the next user's.
	var calls atomic.Int32
	stalled, release := make(chan struct{}), make(chan struct{})
	var released sync.Once
	resume := func() { released.Do(func() { close(release) }) }
	t.Cleanup(func() { resume(); p.aws.Before(nil) })
	p.aws.Before(func(action string) {
		if action == "ListAccessKeys" && calls.Add(1) == 2 {
			close(stalled)
			<-release
		}
	})
	id := p.managedAccount.account.Id
	p.exec(t, `UPDATE backup_storage_accounts SET checked_at=NULL WHERE id=$1`, id)
	first, err := p.f.execution.Queue.Insert(ctx, accountCheck{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stalled:
	case <-time.After(30 * time.Second):
		t.Fatal("the first check never reached the next user")
	}
	// The user is made again, and a check asked for since reads it and reports.
	p.aws.DeleteUser(name)
	p.aws.CreateUser(name, p.path, p.boundary, tags, "")
	p.exec(t, `UPDATE backup_storage_accounts SET checked_at=NULL WHERE id=$1`, id)
	// Another check, such as a periodic one, may claim the account first and report for this one,
	// which then finds nothing due: the report is in once every check but the stalled one has ended.
	runJob(t, p.f, accountCheck{})
	jobsSettled(t, p.f, `platform\_backup\_account\_check\_v1`, first.Job.ID)
	p.exec(t, `UPDATE backup_storage_accounts SET checked_at=NULL WHERE id=$1`, id)
	resume()
	waitFor(t, "the first check didn't finish", 30*time.Second, func() bool {
		var state string
		if err := p.f.st.Pool.QueryRow(ctx, `SELECT state FROM river_job WHERE id=$1`, first.Job.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state == "completed"
	})
	remade := found(t, p.view(t), name)
	if remade.UserId != p.aws.UserID(name) || remade.Id == old.Id || remade.AcknowledgedAt != nil {
		t.Fatalf("the user made again is shown as %+v", remade)
	}
	alertSweep(t, p.f, p.ws)
	if !p.firing(t, remade.Id) || p.firing(t, old.Id) {
		t.Fatalf("the user made again alerts %v, the old one %v", p.firing(t, remade.Id), p.firing(t, old.Id))
	}
}

// An owner asking for a check while one runs doesn't stop that one recording: the check that
// answers the request runs after it. Otherwise asking for checks often enough would keep every
// check from reporting, and the account would keep showing what it found before.
func TestACheckAskedForAgainWhileItRunsStillReports(t *testing.T) {
	p := newPeerUsers(t)
	ctx := context.Background()
	tags := map[string]string{"astilba:installation": p.peer.String()}
	p.aws.CreateUser("astilba-a-"+uuid.NewString(), p.path, p.boundary, tags, "")
	p.check(t)
	p.idle(t)
	fresh := "astilba-b-" + uuid.NewString()
	p.aws.CreateUser(fresh, p.path, p.boundary, tags, "")

	// The first check stalls on its first user's keys, and the one asked for during it on its own.
	first, second := newCallGate(t), newCallGate(t)
	var calls atomic.Int32
	p.aws.Before(func(action string) {
		if action != "ListAccessKeys" {
			return
		}
		switch calls.Add(1) {
		case 1:
			first.stall()
		case 3:
			second.stall()
		}
	})
	t.Cleanup(func() { p.aws.Before(nil) })
	reportedAt := func() time.Time {
		t.Helper()
		var at time.Time
		if err := p.f.st.Pool.QueryRow(ctx, `SELECT reported_at FROM backup_storage_accounts WHERE id=$1`, p.managedAccount.account.Id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := reportedAt()
	p.b.call("POST", p.account+"/check", nil, 204, nil)
	first.reached(t)
	p.b.call("POST", p.account+"/check", nil, 204, nil)
	first.open()
	// The job runs again for the request once the first check has recorded.
	second.reached(t)
	if !reportedAt().After(before) {
		t.Fatal("the check running when a check was asked for again recorded nothing")
	}
	if got := p.view(t); !got.Checking || found(t, got, fresh).UserName != fresh {
		t.Fatalf("after the first check the account shows %+v", got)
	}
	second.open()
	if got := storageAccount(t, p.b, p.base); got.CheckError != nil || found(t, got, fresh).UserName != fresh {
		t.Fatalf("the check asked for again shows %+v", got)
	}
}

// callGate holds a call until it is opened, and says when one has reached it.
type callGate struct {
	arrived, release chan struct{}
	arrive, opened   sync.Once
}

func newCallGate(t *testing.T) *callGate {
	g := &callGate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *callGate) stall() {
	g.arrive.Do(func() { close(g.arrived) })
	<-g.release
}

func (g *callGate) open() { g.opened.Do(func() { close(g.release) }) }

func (g *callGate) reached(t *testing.T) {
	t.Helper()
	select {
	case <-g.arrived:
	case <-time.After(30 * time.Second):
		t.Fatal("the stalled call never came")
	}
}

// A check gives its claim back only while no later claim has replaced it. A stopped check is asked
// for again; a failure is recorded and leaves the account due behind those due for longer, or
// asked for if the owner asked since. A claim that has reported, as one whose record's commit failed
// only to answer may have, has nothing to give back. Claims are counted, so a report stamped later
// than a claim, as one is once the clock has stepped back, doesn't replace it.
func TestAReleasedClaimIsAskedForOrDueAgain(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	// The claims below are made by hand, so no pass may claim the account between them.
	if err := k.f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	q := k.f.st.Queries
	id := k.account.Id
	exec := func(sql string) {
		t.Helper()
		if _, err := k.f.st.Pool.Exec(ctx, `UPDATE backup_storage_accounts SET `+sql+` WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	claim := func() int64 {
		t.Helper()
		var claim int64
		if err := k.f.st.Pool.QueryRow(ctx, `UPDATE backup_storage_accounts SET checked_at=clock_timestamp(),check_claim=check_claim+1,check_error=NULL WHERE id=$1 RETURNING check_claim`, id).Scan(&claim); err != nil {
			t.Fatal(err)
		}
		return claim
	}
	release := func(claim int64, code string) {
		t.Helper()
		arg := db.ReleaseBackupStorageAccountCheckParams{WorkspaceID: k.ws, ID: id, CheckClaim: claim}
		if code != "" {
			arg.CheckError = pgtype.Text{String: code, Valid: true}
		}
		if err := q.ReleaseBackupStorageAccountCheck(ctx, arg); err != nil {
			t.Fatal(err)
		}
	}
	type state struct {
		asked, due, reported bool
		code                 *string
	}
	read := func() state {
		t.Helper()
		var s state
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT checked_at IS NULL,coalesce(checked_at < clock_timestamp()-interval '23 hours',false),reported_claim=check_claim,check_error FROM backup_storage_accounts WHERE id=$1`, id).Scan(&s.asked, &s.due, &s.reported, &s.code); err != nil {
			t.Fatal(err)
		}
		return s
	}

	release(claim(), "")
	if s := read(); !s.asked || s.reported || s.code != nil {
		t.Fatalf("a stopped check left %+v", s)
	}
	release(claim(), "management_failed")
	if s := read(); s.asked || !s.due || !s.reported || s.code == nil || *s.code != "management_failed" {
		t.Fatalf("a failed check left %+v", s)
	}
	claimed := claim()
	exec(`checked_at=NULL`)
	release(claimed, "management_failed")
	if s := read(); !s.asked || !s.reported || s.code == nil {
		t.Fatalf("a check failed after the owner asked again left %+v", s)
	}
	claimed = claim()
	claim()
	release(claimed, "management_failed")
	if s := read(); s.asked || s.due || s.reported || s.code != nil {
		t.Fatalf("a claim a later one replaced was given back: %+v", s)
	}
	claimed = claim()
	claim()
	exec(`checked_at=NULL,reported_at=clock_timestamp(),reported_claim=check_claim`)
	release(claimed, "management_failed")
	if s := read(); !s.asked || s.code != nil {
		t.Fatalf("a claim a later one reported over was given back: %+v", s)
	}
	claimed = claim()
	exec(`reported_at=clock_timestamp(),reported_claim=check_claim`)
	release(claimed, "management_failed")
	if s := read(); s.asked || s.due || s.code != nil {
		t.Fatalf("a claim that had reported was given back: %+v", s)
	}
	claimed = claim()
	exec(`reported_at=clock_timestamp()+interval '1 hour'`)
	release(claimed, "management_failed")
	if s := read(); s.asked || !s.reported || s.code == nil {
		t.Fatalf("a claim made after a report stamped later wasn't given back: %+v", s)
	}
}

// A check claimed after the database's clock stepped back, so that the last report reads as later
// than the claim, still reports, and shows as checking until it has.
func TestACheckRecordsAfterTheClockStepsBack(t *testing.T) {
	p := newPeerUsers(t)
	ctx := context.Background()
	tags := map[string]string{"astilba:installation": p.peer.String()}
	p.aws.CreateUser("astilba-a-"+uuid.NewString(), p.path, p.boundary, tags, "")
	p.check(t)
	p.idle(t)
	fresh := "astilba-b-" + uuid.NewString()
	p.aws.CreateUser(fresh, p.path, p.boundary, tags, "")
	id := p.managedAccount.account.Id
	p.exec(t, `UPDATE backup_storage_accounts SET reported_at=clock_timestamp()+interval '1 hour' WHERE id=$1`, id)

	gate := newCallGate(t)
	p.aws.Before(func(action string) {
		if action == "ListAccessKeys" {
			gate.stall()
		}
	})
	t.Cleanup(func() { p.aws.Before(nil) })
	p.b.call("POST", p.account+"/check", nil, 204, nil)
	gate.reached(t)
	if !p.view(t).Checking {
		t.Fatal("a check claimed after the clock stepped back doesn't show as checking")
	}
	p.aws.Before(nil)
	gate.open()
	var stamped bool
	waitFor(t, "the check claimed after the clock stepped back didn't report", 30*time.Second, func() bool {
		if err := p.f.st.Pool.QueryRow(ctx, `SELECT reported_at < clock_timestamp()+interval '30 minutes' FROM backup_storage_accounts WHERE id=$1`, id).Scan(&stamped); err != nil {
			t.Fatal(err)
		}
		return stamped
	})
	if got := p.view(t); got.Checking || got.CheckError != nil || found(t, got, fresh).UserName != fresh {
		t.Fatalf("the check claimed after the clock stepped back shows %+v", got)
	}
}
