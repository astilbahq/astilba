package integration

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys/awsfake"
	"github.com/google/uuid"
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
	k.idle(t)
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
// The pass still checks the other accounts, and the job tries the account again within moments.
func TestACheckThatFailsInManagementIsShownAndTriedAgain(t *testing.T) {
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
	asked := time.Now()
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=NULL WHERE id=$1`, second.Id)
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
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
	var got map[uuid.UUID]api.BackupStorageAccount
	waitFor(t, "the failed check wasn't shown", 30*time.Second, func() bool {
		got = accounts()
		failed := got[k.account.Id]
		return !failed.Checking && failed.CheckError != nil && *failed.CheckError == "management_failed"
	})
	waitFor(t, "the other account wasn't checked in the same pass", 30*time.Second, func() bool {
		checked := accounts()[second.Id]
		return !checked.Checking && checked.CheckError == nil && checked.CheckedAt != nil && checked.CheckedAt.After(asked)
	})
	alertSweep(t, k.f, k.ws)
	if !accountAlerting(t, k.b, k.base, k.account.Id) {
		t.Fatal("a check that failed in management raised no alert")
	}

	// Once management can open the credential again, the job's retry checks the account.
	k.exec(t, `UPDATE backup_storage_accounts SET encrypted_credential=$2 WHERE id=$1`, k.account.Id, sealed)
	waitFor(t, "the failed check wasn't tried again", 30*time.Second, func() bool {
		a := accounts()[k.account.Id]
		return !a.Checking && a.CheckError == nil
	})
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
	k.idle(t)
	ctx := context.Background()
	reported := func() time.Time {
		var at time.Time
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT reported_at FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '5 minutes',reported_at=now()-interval '6 minutes' WHERE id=$1`, k.account.Id)
	young := reported()
	runJob(t, k.f, accountCheck{})
	if !reported().Equal(young) || !storageAccountNow(t, k.b, k.base).Checking {
		t.Fatal("a claim within its lease was taken from its check")
	}
	k.exec(t, `UPDATE backup_storage_accounts SET checked_at=now()-interval '11 minutes',reported_at=now()-interval '12 minutes' WHERE id=$1`, k.account.Id)
	lapsed := reported()
	runJob(t, k.f, accountCheck{})
	if !reported().After(lapsed) {
		t.Fatal("a lapsed claim wasn't checked again")
	}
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
// check asked for since, records nothing. Its listing would show the old user, with the owner's
// acknowledgement of it, in place of the new one, which would then raise no alert.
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
	runJob(t, p.f, accountCheck{})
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
