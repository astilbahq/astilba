package integration

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A restore of a lost server's snapshot from a managed destination is given a key of its own,
// minted for the new primary and reaching only the policy's repository, and the key is revoked
// once the restore ends. A repeated request reuses the restore and its key.
func TestARestoreFromAManagedDestinationGetsItsOwnKey(t *testing.T) {
	// A write holds the workspace's revocation turn from before the restore can end, so no pass,
	// asked for or periodic, latches the restore's key before the test's latch below: each skips it
	// while the turn is held.
	var holder pgx.Tx
	g, a, l, recoveryKeys := restoreWithItsOwnKey(t, func(g *revokedGroup) {
		var err error
		if holder, err = g.f.st.Pool.Begin(g.ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { holder.Rollback(g.ctx) })
		if _, err = holder.Exec(g.ctx, `SELECT FROM backup_key_revocation_turns WHERE workspace_id=$1 FOR UPDATE`, g.ws); err != nil {
			t.Fatal(err)
		}
	})
	key := recoveryKeys()[0]
	var accessKey, scope string
	if err := g.f.st.Pool.QueryRow(g.ctx, `SELECT access_key_id,scope FROM backup_storage_keys WHERE id=$1`, key.Id).Scan(&accessKey, &scope); err != nil {
		t.Fatal(err)
	}
	if want := "astilba/" + g.ws.String() + "/" + l.policy.ID.String() + "/"; scope != want {
		t.Fatalf("the restore's key reaches %q, want only %q", scope, want)
	}
	_, r := g.restoreCommand(t, l.b)
	if r.Installation.Access.AccessKey != accessKey || r.Installation.Access.Password != "fixture-repository-password" {
		t.Fatalf("the restore was released %q, not its own key", r.Installation.Access.AccessKey)
	}
	cred := awskeys.Credential{AccessKeyID: accessKey, SecretAccessKey: r.Installation.Access.SecretKey}

	// While the write holds the workspace's revocation turn, the latch skips the restore's key
	// rather than wait on the turn as it commits.
	latch, cancel := context.WithTimeout(g.ctx, 5*time.Second)
	n, err := g.f.st.Queries.LatchEndedRecoveryKeys(latch)
	cancel()
	if err != nil || n != 0 {
		t.Fatalf("with the workspace's revocation turn held the latch latched %d keys: %v", n, err)
	}
	if keys := recoveryKeys(); len(keys) != 1 || keys[0].State != "active" {
		t.Fatalf("with the workspace's revocation turn held the restore's key is %+v", keys)
	}
	if err = holder.Rollback(g.ctx); err != nil {
		t.Fatal(err)
	}

	// The restore has ended, so the sweep revokes its key.
	if _, err := g.f.execution.Queue.Insert(g.ctx, keySweep{}, nil); err != nil {
		t.Fatal(err)
	}
	g.waitFor(t, "the restore's key to be revoked", func() bool {
		keys := recoveryKeys()
		return len(keys) == 1 && keys[0].State == "revoked"
	})
	for _, u := range a.aws.Users(awskeys.Path(g.ws.String())) {
		if u == key.UserName {
			t.Fatal("the restore's user is still at AWS")
		}
	}
	if err := a.reach(cred, "astilba/"+g.ws.String()+"/"+l.policy.ID.String()+"/"); !errors.Is(err, awskeys.ErrCredential) {
		t.Fatal("the restore's revoked key still works:", err)
	}
}

// restoreWithItsOwnKey restores a lost server's snapshot from a managed destination, checks the
// restore was given one key of its own, for the new primary, and waits for the restore to succeed.
// recoveryKeys lists the restore's policy's destination's recovery keys. before, if not nil, is
// called just before the restore is asked for.
func restoreWithItsOwnKey(t *testing.T, before func(*revokedGroup)) (g *revokedGroup, a managedAccount, l lostFiles, recoveryKeys func() []api.BackupStorageKey) {
	t.Helper()
	g = newRevokedGroup(t, 3)
	a = newManagedAccount(t, g.f, g.b, g.ws)
	l = g.lostFilesOn(t, map[string]any{"name": "Managed", "kind": "s3", "serverId": g.hosts[0].id, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": a.account.Id})
	g.revoke(t, l.gone)
	g.applied(t, &l.e, g.replace(&l.e, l.b.id, l.volume))
	g.reports(t, l.b, func(c *api.AgentCapabilities, _ *api.HostPreflight) {
		yes := true
		c.RecoveryRestore = &yes
	})

	if before != nil {
		before(g)
	}
	request := recoveryRequest(l.snapshot)
	got := g.recover(l, l.policy, request)
	var op api.Operation
	if got.err != nil || got.status != http.StatusAccepted || json.Unmarshal(got.body, &op) != nil {
		t.Fatalf("restore = %d %s %v", got.status, got.body, got.err)
	}
	if again := g.recover(l, l.policy, request); again.status != http.StatusAccepted || !strings.Contains(string(again.body), op.Id.String()) {
		t.Fatalf("a repeated request started another restore: %d %s", again.status, again.body)
	}
	recoveryKeys = func() []api.BackupStorageKey {
		var list []api.BackupDestination
		g.b.call("GET", g.base+"/backup-destinations", nil, 200, &list)
		var out []api.BackupStorageKey
		for _, d := range list {
			if d.Id == l.policy.DestinationID {
				for _, k := range d.Keys {
					if k.Purpose == "recovery" {
						out = append(out, k)
					}
				}
			}
		}
		return out
	}
	if keys := recoveryKeys(); len(keys) != 1 || keys[0].ServerId != l.b.id {
		t.Fatalf("the restore's keys are %+v, want one for the new primary", keys)
	}
	if state := g.finished(t, op.Id); state != "succeeded" {
		t.Fatalf("restore ended %s", state)
	}
	return g, a, l, recoveryKeys
}

// recoveryKeyColumns are backup_storage_keys' columns a clone copies, all but the generated one.
const recoveryKeyColumns = "id,workspace_id,account_id,destination_id,holder_server_id,purpose,recovery_request,recovery_policy_id,recovery_snapshot,recovery_id,scope,user_name,access_key_id,state,mint_deadline,handed_over,activated_at,revoked_at,installs,install_attempts,install_next_at,found_tags,encrypted_secret,created_at,next_attempt_at,attempts,last_error"

// An import can bring in thousands of recovery keys whose restores have ended, dated as early as it
// likes. The latch takes at most 1,000 a statement, each workspace's oldest before any workspace's
// second, so another workspace's key whose restore just ended is latched in the first statement.
func TestManyEndedRecoveryKeysDontHoldUpAnotherWorkspacesLatch(t *testing.T) {
	g, _, _, recoveryKeys := restoreWithItsOwnKey(t, nil)
	key := recoveryKeys()[0]
	other := g.b.createWorkspaceWithoutMFARequirement("Other").Id
	// No sweep runs from here on, so only the test latches the clones. One may have latched the
	// restore's key already, so the clones are made active.
	if err := g.f.execution.Stop(g.ctx); err != nil {
		t.Fatal(err)
	}
	// The clones skip the foreign keys, which only the restore's workspace's rows satisfy, and so
	// the trigger that makes a workspace's revocation turn; the other workspace's is made by hand.
	// Each clone has its own recovery and operation, as each key must.
	tx, err := g.f.st.Pool.Begin(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(g.ctx)
	clone := `WITH source AS (
		SELECT k.*,r.id AS recovery,r.operation_id FROM backup_storage_keys k JOIN backup_recoveries r ON r.workspace_id = k.workspace_id AND r.id = k.recovery_id WHERE k.id = $1
	), clones AS (
		SELECT gen_random_uuid() AS key,gen_random_uuid() AS recovery,gen_random_uuid() AS operation,n FROM generate_series(1,$3::int) n
	), operations AS (
		INSERT INTO execution_operations SELECT (jsonb_populate_record(NULL::execution_operations,to_jsonb(o) || jsonb_build_object('id',c.operation,'workspace_id',$2::uuid,
			'request_key',c.operation,'generation',1000000 + c.n,'plan_id',NULL,'visual_plan_id',NULL,'job_id',NULL))).*
		FROM execution_operations o,source s,clones c WHERE o.workspace_id = s.workspace_id AND o.id = s.operation_id
	), recoveries AS (
		INSERT INTO backup_recoveries SELECT (jsonb_populate_record(NULL::backup_recoveries,to_jsonb(r) || jsonb_build_object('id',c.recovery,'operation_id',c.operation,'workspace_id',$2::uuid))).*
		FROM backup_recoveries r,source s,clones c WHERE r.workspace_id = s.workspace_id AND r.id = s.recovery
	)
	INSERT INTO backup_storage_keys(` + recoveryKeyColumns + `) SELECT x.` + strings.ReplaceAll(recoveryKeyColumns, ",", ",x.") + ` FROM source s,clones c,
		jsonb_populate_record(NULL::backup_storage_keys,to_jsonb(s) || jsonb_build_object('id',c.key,'recovery_id',c.recovery,'workspace_id',$2::uuid,
			'state','active','user_name','astilba-clone-'||c.key,'recovery_request','clone-'||c.key,'access_key_id',NULL,'activated_at',NULL,'encrypted_secret',NULL,'created_at',$4::timestamptz)) x`
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SET LOCAL session_replication_role = replica`, nil},
		{clone, []any{key.Id, g.ws, 1000, "2000-01-01T00:00:00Z"}},
		{clone, []any{key.Id, other, 1, "2026-01-01T00:00:00Z"}},
		{`INSERT INTO backup_key_revocation_turns(workspace_id,ready_at) VALUES ($1,'infinity') ON CONFLICT DO NOTHING`, []any{other}},
	} {
		if _, err = tx.Exec(g.ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(g.ctx); err != nil {
		t.Fatal(err)
	}
	n, err := g.f.st.Queries.LatchEndedRecoveryKeys(g.ctx)
	if err != nil || n != 1000 {
		t.Fatalf("the latch latched %d keys: %v", n, err)
	}
	latched := map[uuid.UUID]int{}
	rows, err := g.f.st.Pool.Query(g.ctx, `SELECT workspace_id,count(*) FROM backup_storage_keys WHERE user_name LIKE 'astilba-clone-%' AND state='revoking' GROUP BY workspace_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ws uuid.UUID
		var count int
		if err = rows.Scan(&ws, &count); err != nil {
			t.Fatal(err)
		}
		latched[ws] = count
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if latched[other] != 1 || latched[g.ws] != 999 {
		t.Fatalf("the latch latched %v, want the other workspace's one key and 999 of the import's", latched)
	}
}
