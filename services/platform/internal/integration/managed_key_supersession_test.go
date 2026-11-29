package integration

import (
	"context"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/google/uuid"
)

// The sweep lists superseded keys across workspaces, outside their turns. A key whose replacement
// is latched between that listing and its own workspace's turn is the destination's only key in
// use again, so the turn leaves it active rather than superseding it.
func TestASupersessionReadBeforeTheNewKeyWasLatchedKeepsTheOldKey(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	old := d.Keys[0].Id
	// A periodic key job can start beside the sweep under test, and the turn's wait may then be
	// its, so the race is run again with the next rotation.
	for attempt := 1; ; attempt++ {
		minted, raced := k.raceSupersession(t, d.Id, policy.ID, old)
		if raced {
			if state, last := k.keyState(t, old); state != "active" {
				t.Fatalf("with its replacement latched, the old key is %s (%s)", state, last)
			}
			return
		}
		if attempt == 3 {
			t.Fatal("other key jobs ran beside the sweep under test on every attempt")
		}
		t.Logf("attempt %d: another key job ran beside the sweep under test", attempt)
		waitFor(t, "the old key wasn't superseded", 30*time.Second, func() bool {
			state, _ := k.keyState(t, old)
			return state != "active"
		})
		old = minted
	}
}

// raceSupersession rotates d's key from old, then has the sweep list old as superseded while the
// test holds the workspace's turn, and latches the new key before the sweep's turn comes. It
// reports false, leaving the sweep to supersede old, if another key job ran beside the sweep.
func (k *keysFixture) raceSupersession(t *testing.T, d, policy, old uuid.UUID) (minted uuid.UUID, raced bool) {
	t.Helper()
	k.b.call("POST", k.base+"/backup-destinations/"+d.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	minted = k.rotated(t, d, old).Id

	// The test holds the workspace's turn, and the server then reports the new key's generation,
	// so the sweep lists the old key as superseded and waits to latch it. Meanwhile the new key is
	// latched, as the account check does once its user is gone. The re-mint still takes the turn
	// once more as it ends, so the hold waits for the key jobs to finish first: only the sweep
	// under test may be the one that waits for it.
	ctx := context.Background()
	backupJobs := func(except int64) (n int) {
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind LIKE 'platform\_backup\_%' AND state IN ('available','running') AND id <> $1`, except).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitFor(t, "the key jobs didn't finish", 30*time.Second, func() bool { return backupJobs(0) == 0 })
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var pid int32
	if err = tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, k.ws); err != nil {
		t.Fatal(err)
	}
	k.exec(t, `UPDATE backup_policies p SET status=jsonb_build_object('enabled',true,'generation',i->'generation')
		FROM backup_storage_keys k CROSS JOIN LATERAL jsonb_array_elements(k.installs) i
		WHERE k.id=$1 AND p.id=$2 AND i->>'policy'=p.id::text`, minted, policy)
	inserted, err := k.f.execution.Queue.Insert(ctx, keySweep{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sweep didn't wait for the workspace's turn", 30*time.Second, func() bool {
		var waiting bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE '%LockWorkspaceByID%')`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	if backupJobs(inserted.Job.ID) != 0 {
		return minted, false
	}
	if _, err = tx.Exec(ctx, `UPDATE backup_storage_keys SET state='revoking',last_error='user_missing',next_attempt_at=now() WHERE id=$1`, minted); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the sweep didn't complete", 30*time.Second, func() bool {
		var state string
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state FROM river_job WHERE id=$1`, inserted.Job.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state == "completed"
	})
	return minted, true
}

// Key installs read every workspace's policies in one statement. A policy whose configured and
// reported generations no statement could cast, as a crafted archive could once write, leaves the
// others' installs and supersessions alone.
func TestAMalformedPolicyDoesntStopOtherKeyInstalls(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	k.exec(t, `UPDATE backup_policies SET configuration=jsonb_set(configuration,'{generation}','"x"'),status='{"generation":"x"}' WHERE id=$1`, k.other.policy.ID)
	old := d.Keys[0]
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	k.rotated(t, d.Id, old.Id)
	if b := k.installed(t); b.Installation.Policy.ID != policy.ID {
		t.Fatalf("installed %s, want %s", b.Installation.Policy.ID, policy.ID)
	}
	// The pass that supersedes the old key may leave its revocation to a later one, when a sweep an
	// owner action asked for holds the key's claim.
	waitFor(t, "after the server installed the new key, the old one wasn't revoked", 30*time.Second, func() bool {
		k.exec(t, `UPDATE backup_storage_keys SET next_attempt_at=now() WHERE id=$1 AND state='revoking'`, old.Id)
		k.run(t, keySweep{})
		state, _ := k.keyState(t, old.Id)
		return state == "revoked"
	})
}
