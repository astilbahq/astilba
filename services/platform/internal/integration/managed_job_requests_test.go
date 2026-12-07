package integration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys/awsfake"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// The owner's actions ask for the key sweep, the account check or a destination's re-mint to run
// now. River takes a job asked for while the same job runs for that one, so these tests make the
// request in the moment between a running job's last read and its end, and check that it is acted
// on at once rather than at the next periodic pass, ten minutes on for the account check and a
// re-mint, and a minute for the sweep.

// jobHold holds a running unique job's row, as River's insert of the same job does while its
// transaction is open, so that the job can't be marked completed until the hold ends.
type jobHold struct {
	tx  pgx.Tx
	pid int32
}

func holdRunningJob(t *testing.T, f *fixture, kind string) *jobHold {
	t.Helper()
	ctx := context.Background()
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(ctx) })
	h := &jobHold{tx: tx}
	if err = tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&h.pid); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err = tx.QueryRow(ctx, `SELECT id FROM river_job WHERE kind=$1 AND state='running' AND unique_key IS NOT NULL FOR UPDATE`, kind).Scan(&id); err != nil {
		t.Fatalf("no %s job is running: %v", kind, err)
	}
	return h
}

// waiting waits until at least n sessions wait for the hold, directly or behind another.
func (h *jobHold) waiting(t *testing.T, f *fixture, n int, what string) {
	t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		var waiting int
		// A session queued behind one already waiting for the hold is blocked by that one.
		if err := f.st.Pool.QueryRow(ctx, `WITH RECURSIVE waiting(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
				UNION SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid = ANY(pg_blocking_pids(a.pid)))
			SELECT count(*) FROM waiting`, h.pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			break
		}
	}
	// What each session waits on says what held the job up instead.
	rows, err := f.st.Pool.Query(ctx, `SELECT pid,COALESCE(state,''),COALESCE(wait_event_type,''),COALESCE(wait_event,''),pg_blocking_pids(pid)::text,left(COALESCE(query,''),200) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()`)
	if err == nil {
		for rows.Next() {
			var pid int32
			var state, kind, event, blockers, query string
			if rows.Scan(&pid, &state, &kind, &event, &blockers, &query) == nil {
				t.Logf("%d %s %s %s blocked by %s: %s", pid, state, kind, event, blockers, query)
			}
		}
		rows.Close()
	}
	t.Fatalf("%s (hold %d)", what, h.pid)
}

func (h *jobHold) release(t *testing.T) {
	t.Helper()
	if err := h.tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// gate holds the fake AWS's first call of action until open is called, and says when that call
// has arrived.
func gate(t *testing.T, fake *awsfake.AWS, action string) (arrived <-chan struct{}, open func()) {
	t.Helper()
	reached, opened := make(chan struct{}), make(chan struct{})
	var once, closing sync.Once
	fake.Before(func(a string) {
		if a == action {
			once.Do(func() {
				close(reached)
				select {
				case <-opened:
				case <-time.After(30 * time.Second):
				}
			})
		}
	})
	t.Cleanup(func() { fake.Before(nil) })
	open = func() { closing.Do(func() { close(opened) }) }
	t.Cleanup(open)
	return reached, open
}

func arrive(t *testing.T, arrived <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-arrived:
	case <-time.After(30 * time.Second):
		t.Fatal(what)
	}
}

// idle waits until no key sweep, account check or re-mint is queued or running. A job asked for
// again as it ends is inserted as it completes, so none can be between the two.
func (k *keysFixture) idle(t *testing.T) {
	t.Helper()
	backupJobsIdle(t, k.f)
}

// backupJobsIdle is idle for f's installation.
func backupJobsIdle(t *testing.T, f *fixture) {
	t.Helper()
	jobsSettled(t, f, `platform\_backup\_%`)
}

// jobsSettled waits until no job whose kind is LIKE kinds, other than those in except, is waiting
// to run, running or waiting to be retried. A job that work asks for again as one ends is
// inserted in the transaction that completes the one ending, so the count never passes through
// nothing between the two.
func jobsSettled(t *testing.T, f *fixture, kinds string, except ...int64) {
	t.Helper()
	ctx := context.Background()
	unsettled := func() (n int) {
		if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind LIKE $1 AND state IN ('available','pending','running','retryable','scheduled') AND id <> ALL($2::bigint[])`, kinds, append([]int64{}, except...)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for deadline := time.Now().Add(30 * time.Second); unsettled() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().Before(deadline) {
			continue
		}
		rows, err := f.st.Pool.Query(ctx, `SELECT id,kind,state,attempt,coalesce(errors::text,'') FROM river_job WHERE kind LIKE $1 AND state IN ('available','pending','running','retryable','scheduled') AND id <> ALL($2::bigint[])`, kinds, append([]int64{}, except...))
		if err == nil {
			for rows.Next() {
				var id int64
				var kind, state, failures string
				var attempt int
				if rows.Scan(&id, &kind, &state, &attempt, &failures) == nil {
					t.Logf("job %d %s %s attempt %d %s", id, kind, state, attempt, failures)
				}
			}
			rows.Close()
		}
		t.Fatalf("the %s jobs didn't finish", kinds)
	}
}

// stopWorkers stops f's workers, waiting for the jobs they are running, so that no job runs until
// the returned start is called: neither a pass work asks for nor a periodic one, nor the start-up
// runs a re-elected leader queues. A test whose steps read or move what the key sweep claims, such
// as install or re-mint turns, between its own writes and its own claims, takes those steps with
// the workers stopped; River's periodic passes come every minute, and a test can't rule one out by
// timing. Jobs asked for meanwhile wait, and run once start has started the workers again. start
// returns once the restarted workers have queued their start-up runs and the backup jobs among
// them, and any asked for meanwhile, have finished, as the fixture's had before its first step. A test that ends with the workers stopped
// needn't call it.
func stopWorkers(t *testing.T, f *fixture) (start func()) {
	t.Helper()
	ctx := context.Background()
	if err := f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		var last int64
		if err := f.st.Pool.QueryRow(ctx, `SELECT coalesce(max(id),0) FROM river_job`).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if err := f.execution.Start(ctx); err != nil {
			t.Fatal(err)
		}
		// The client queues its start-up runs in one transaction once it is elected again, each
		// marked periodic; the key job's is never merged into another, so once it is there, so are
		// the backup jobs', which idle then waits for.
		waitFor(t, "the restarted workers queued no start-up runs", 30*time.Second, func() bool {
			var queued bool
			if err := f.st.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM river_job WHERE kind='platform_custody_keys_v1' AND metadata @> '{"periodic":true}' AND id > $1)`, last).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			return queued
		})
		backupJobsIdle(t, f)
	}
}

// storageAccount is the one storage account of the workspace at base, once its check, if one is
// under way, has reported.
func storageAccount(t *testing.T, b *browser, base string) api.BackupStorageAccount {
	t.Helper()
	var got api.BackupStorageAccount
	waitFor(t, "the account check didn't report", 30*time.Second, func() bool {
		var list []api.BackupStorageAccount
		b.call("GET", base+"/backup-storage-accounts", nil, 200, &list)
		if len(list) != 1 {
			t.Fatalf("accounts %+v", list)
		}
		got = list[0]
		return !got.Checking
	})
	return got
}

// secondAccount is another workspace of the fixture's owner, with a storage account in the same
// fake AWS account under that workspace's path, once its first check has reported. The two
// workspaces' owner actions lock none of each other's rows.
type secondAccount struct {
	ws            uuid.UUID
	base, account string
}

func (k *keysFixture) secondAccount(t *testing.T) secondAccount {
	t.Helper()
	return k.workspaceAccount(t, "Second")
}

// workspaceAccount makes a workspace named name with a storage account of its own in the fixture's
// AWS account.
func (k *keysFixture) workspaceAccount(t *testing.T, name string) secondAccount {
	t.Helper()
	w := k.b.createWorkspaceWithoutMFARequirement(name)
	admin := k.aws.AddAdmin(awsfake.Admin{Name: "astilba-admin-" + strings.ToLower(name), Path: "/", Within: awskeys.Path(w.Id.String()), Boundary: k.boundary})
	o := secondAccount{ws: w.Id, base: "/api/v1/workspaces/" + w.Id.String()}
	var a api.BackupStorageAccount
	k.b.call("POST", o.base+"/backup-storage-accounts", map[string]any{"name": "Backups", "accessKeyId": admin.AccessKeyID, "secretAccessKey": admin.SecretAccessKey, "boundary": k.boundary, "keyRotationDays": 90}, 201, &a)
	o.account = o.base + "/backup-storage-accounts/" + a.Id.String()
	storageAccount(t, k.b, o.base)
	return o
}

// A check the owner asks for as the account check's last claim passes the account by, which it
// does while the request's transaction has the account's row, runs once that job has ended.
func TestACheckAskedForAsTheAccountCheckEndsRuns(t *testing.T) {
	k := newKeysFixture(t)
	o := k.secondAccount(t)
	listing, list := gate(t, k.aws, "ListUsers")
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	arrive(t, listing, "the first account's check never listed its users")
	hold := holdRunningJob(t, k.f, "platform_backup_account_check_v1")
	asked := k.b.send("POST", o.account+"/check", nil)
	hold.waiting(t, k.f, 1, "the second account's check didn't ask for the running job")
	list()
	hold.waiting(t, k.f, 2, "the account check didn't end")
	hold.release(t)
	if r := <-asked; r.err != nil || r.status != 204 {
		t.Fatalf("the check answered %d %s %v", r.status, r.body, r.err)
	}
	waitFor(t, "the check asked for as the account check ended didn't run", 20*time.Second, func() bool {
		var list []api.BackupStorageAccount
		k.b.call("GET", o.base+"/backup-storage-accounts", nil, 200, &list)
		return len(list) == 1 && !list[0].Checking
	})
}

// A found user the owner revokes as the key sweep's last claim passes it by, which it does since
// the user's row hasn't committed, is revoked once that pass has ended.
func TestARevocationAskedForAsTheKeySweepEndsRuns(t *testing.T) {
	k := newKeysFixture(t)
	o := k.secondAccount(t)
	first, second := "astilba-"+uuid.NewString(), "astilba-"+uuid.NewString()
	tags := map[string]string{"astilba:installation": uuid.NewString()}
	k.aws.CreateUser(first, awskeys.Path(k.ws.String()), k.boundary, tags, "")
	k.aws.CreateUser(second, awskeys.Path(o.ws.String()), k.boundary, tags, "")
	firstAccount := k.base + "/backup-storage-accounts/" + k.account.Id.String()
	for _, account := range []struct{ base, route string }{{k.base, firstAccount}, {o.base, o.account}} {
		k.b.call("POST", account.route+"/check", nil, 204, nil)
		if got := storageAccount(t, k.b, account.base); len(got.FoundUsers) != 1 {
			t.Fatalf("the check found %+v", got.FoundUsers)
		}
	}
	// Only a revocation deletes a user's policies.
	revoking, revoke := gate(t, k.aws, "DeleteUserPolicy")
	k.b.call("POST", firstAccount+"/found-users/"+first+"/revoke", nil, 204, nil)
	arrive(t, revoking, "the sweep never revoked the first user")
	storageAccount(t, k.b, k.base)
	hold := holdRunningJob(t, k.f, "platform_backup_key_sweep_v1")
	asked := k.b.send("POST", o.account+"/found-users/"+second+"/revoke", nil)
	hold.waiting(t, k.f, 1, "the second revocation didn't ask for the running sweep")
	revoke()
	hold.waiting(t, k.f, 2, "the sweep didn't end")
	hold.release(t)
	if r := <-asked; r.err != nil || r.status != 204 {
		t.Fatalf("the revocation answered %d %s %v", r.status, r.body, r.err)
	}
	waitFor(t, "the user revoked as the sweep ended wasn't revoked", 20*time.Second, func() bool { return k.aws.UserID(second) == "" })
	if k.aws.UserID(first) != "" {
		t.Fatal("the first user wasn't revoked")
	}
}

// The owner's retry while a re-mint runs has the sweep claim the destination again, and that claim
// is taken for the running job, which then makes the key the retry asked for.
func TestARetryAskedForWhileAReMintRunsMintsOnceItEnds(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	old := d.Keys[0]
	destination := k.base + "/backup-destinations/" + d.Id.String()
	k.aws.Fail("CreateAccessKey", "AccessDenied")
	k.b.call("POST", destination+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	waitFor(t, "the failed rotation recorded no error", 30*time.Second, func() bool {
		return k.destinations()[d.Id].RemintError != nil
	})

	// The retried mint waits at AWS. Meanwhile the owner revokes the key it is making, so the
	// destination needs one again, and retries.
	creating, create := gate(t, k.aws, "CreateAccessKey")
	k.b.call("POST", destination+"/retry", nil, 204, nil)
	k.run(t, keySweep{})
	arrive(t, creating, "the retried rotation never made a key")
	minting := k.serverKeys(d.Id)["minting"]
	if len(minting) != 1 {
		t.Fatalf("while the mint waits, the keys are %+v", k.serverKeys(d.Id))
	}
	k.b.call("POST", destination+"/keys/"+minting[0].Id.String()+"/revoke", nil, 204, nil)
	k.b.call("POST", destination+"/retry", nil, 204, nil)
	k.run(t, keySweep{})
	var claimed bool
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT remint_next_at > now() FROM backup_destinations WHERE id=$1`, d.Id).Scan(&claimed); err != nil || !claimed {
		t.Fatalf("the sweep didn't claim the destination again: %v", err)
	}
	create()
	k.rotated(t, d.Id, old.Id)
	// The re-mint records its success once the key it made is active.
	waitFor(t, "after the retry, the destination still shows its failure", 30*time.Second, func() bool { return k.destinations()[d.Id].RemintError == nil })
}

// requested is how management inserts the key sweep and the account check (keySweepNow,
// accountCheckNow): one try, and a slot that a job waiting to retry doesn't hold.
var requested = &river.InsertOpts{MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}

// A job whose process was killed stays running, holding its slot, until River's rescuer frees it.
// That is a few minutes for a kind that runs each minute, such as the key sweep, rather than the
// hour it was. The account check, whose pass may run for nine and a half minutes, is left alone
// until its Timeout, a minute after the pass must have ended, and then freed, so the checks that
// delete unmanaged keys run again.
func TestAKilledJobFreesItsSlotWithinMinutes(t *testing.T) {
	k := newKeysFixture(t)
	k.idle(t)
	ctx := context.Background()
	if err := k.f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	killed := func(job river.JobArgs, ran time.Duration) int64 {
		t.Helper()
		inserted, err := k.f.execution.Queue.Insert(ctx, job, requested)
		if err != nil {
			t.Fatal(err)
		}
		k.exec(t, `UPDATE river_job SET state='running',attempt=1,attempted_at=now()-make_interval(secs => $2),attempted_by=ARRAY['killed'] WHERE id=$1`, inserted.Job.ID, ran.Seconds())
		return inserted.Job.ID
	}
	state := func(id int64) string {
		t.Helper()
		var s string
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state FROM river_job WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	restart := func() {
		t.Helper()
		if err := k.f.execution.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if err := k.f.execution.Start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// River rescues the key sweep after three minutes, and the account check after ten and a half.
	sweep := killed(keySweep{}, 4*time.Minute)
	check := killed(accountCheck{}, 9*time.Minute)
	restart()
	waitFor(t, "the killed key sweep wasn't freed", 60*time.Second, func() bool { return state(sweep) == "discarded" })
	if got := state(check); got != "running" {
		t.Fatalf("an account check that may still be running is %s", got)
	}
	// Until then it holds the slot: a check asked for is taken for it, and no other is queued.
	listings := k.aws.Calls("ListUsers")
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	var since int
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind=$1 AND id>$2`, accountCheck{}.Kind(), check).Scan(&since); err != nil {
		t.Fatal(err)
	}
	if since != 0 {
		t.Fatalf("while the killed check holds its slot, %d checks were queued", since)
	}

	k.exec(t, `UPDATE river_job SET attempted_at=now()-interval '11 minutes' WHERE id=$1`, check)
	restart()
	waitFor(t, "the killed account check wasn't freed", 60*time.Second, func() bool { return state(check) == "discarded" })
	// Once it is freed, the check asked for while it held the slot runs.
	waitFor(t, "the check asked for while the slot was held never ran", 90*time.Second, func() bool { return k.aws.Calls("ListUsers") > listings })
	if got := storageAccount(t, k.b, k.base); got.CheckError != nil {
		t.Fatalf("the check asked for while the slot was held shows %+v", got)
	}
}
