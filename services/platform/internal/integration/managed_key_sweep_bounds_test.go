package integration

import (
	"context"
	"encoding/json/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
)

// craftedKeys gives the destination of o's crafted policy n active server keys, as an import can:
// the archive caps records at 10,000 and nothing limits a destination's active server keys. The
// newest lists installs up to their 64 KB limit, every one of the crafted policy at the generation
// it reports except the last, so its holder hasn't installed it and checking that reads all of
// them. It returns the newest key's id.
func craftedKeys(t *testing.T, k *keysFixture, o secondAccount, crafted *reportingPolicy, n int) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	crafted.reports(t, crafted.policy.Generation)
	reported := map[string]any{"policy": crafted.policy.ID.String(), "generation": crafted.policy.Generation}
	installs := []map[string]any{}
	var raw []byte
	for {
		next := append(append([]map[string]any{}, installs...), reported)
		pending := append(append([]map[string]any{}, next...), map[string]any{"policy": crafted.policy.ID.String(), "generation": crafted.policy.Generation + 1})
		encoded, err := stablejson.Marshal(pending)
		if err != nil {
			t.Fatal(err)
		}
		// The limit is on PostgreSQL's text of the column, which spaces the JSON out.
		if len(encoded)+4*len(pending) > 65536 {
			break
		}
		installs, raw = next, encoded
	}
	if len(installs) < 800 {
		t.Fatalf("the newest key lists %d installs", len(installs))
	}
	newest := uuid.New()
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,access_key_id,state,activated_at,encrypted_secret,installs)
		SELECT CASE WHEN g = $7 THEN $8 ELSE gen_random_uuid() END,$1,$2,$3,$4,'server',$5,'astilba-crafted-'||g,'AKIACRAFTED'||lpad(g::text,8,'0'),'active',
			clock_timestamp() - interval '1 second' * ($7 - g),'\x00'::bytea,CASE WHEN g = $7 THEN $6::jsonb ELSE '[]'::jsonb END
		FROM generate_series(1,$7::int) g`,
		o.ws, account, crafted.policy.DestinationID, crafted.server, "astilba/"+o.ws.String()+"/", string(raw), n, newest); err != nil {
		t.Fatal(err)
	}
	var fits bool
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT octet_length(installs::text) <= 65536 AND jsonb_array_length(installs) = $2 FROM backup_storage_keys WHERE id=$1`, newest, len(installs)+1).Scan(&fits); err != nil || !fits {
		t.Fatalf("the newest key's installs aren't as crafted: %v", err)
	}
	return newest
}

// reports records that the policy's server reports it at generation.
func (p *reportingPolicy) reports(t *testing.T, generation int64) {
	t.Helper()
	raw, err := stablejson.Marshal(backup.Status{Enabled: true, PolicyID: p.policy.ID, Generation: generation, Next: time.Now().Add(time.Hour), Runs: []backup.Run{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.f.st.Pool.Exec(context.Background(), `UPDATE backup_policies SET status=$3 WHERE workspace_id=$1 AND id=$2`, p.ws, p.policy.ID, raw); err != nil {
		t.Fatal(err)
	}
}

// activeKeys counts a destination's active server keys.
func (k *keysFixture) activeKeys(t *testing.T, ws, destination uuid.UUID) int {
	t.Helper()
	var n int
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM backup_storage_keys WHERE workspace_id=$1 AND destination_id=$2 AND purpose='server' AND state='active'`, ws, destination).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// An import can give one destination about 10,000 active server keys, whose newest lists installs
// up to their limit, one not yet installed, and that workspace can hold its own lock through the
// sweep. Checking whether its keys are superseded used to cost the whole pass, so no workspace's
// keys were latched, installed or revoked. Now another workspace's rotated key is still latched and
// its old key revoked at AWS in the same pass. Once the crafted policy reports its install, one
// pass latches all the imported workspace's older keys, a thousand at a time within its share of
// latching's part, and still revokes the other workspace's next rotated key.
func TestAnImportsKeysCantHoldUpAnotherWorkspacesRevocation(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	old := d.Keys[0]
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	minted := k.rotated(t, d.Id, old.Id)

	// The other workspace has thousands of revoked keys, which every claim and listing passes by.
	const revoked = 6000
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,access_key_id,state,activated_at,revoked_at,encrypted_secret)
		SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-revoked-'||g,'AKIAREVOKED'||lpad(g::text,8,'0'),'revoked',clock_timestamp(),clock_timestamp(),'\x00'::bytea
		FROM backup_storage_keys k,generate_series(1,$2::int) g WHERE k.id=$1`, old.Id, revoked); err != nil {
		t.Fatal(err)
	}

	o := k.secondAccount(t)
	crafted := newReportingPolicy(t, k.f, k.b, o.ws, "Crafted")
	const imported = 9990
	newest := craftedKeys(t, k, o, crafted, imported)
	if _, err := k.f.st.Pool.Exec(ctx, `ANALYZE backup_storage_keys`); err != nil {
		t.Fatal(err)
	}
	if got, err := k.f.st.Queries.SupersessionCandidates(ctx); err != nil || len(got) != 2 {
		t.Fatalf("candidates %+v, want the two workspaces' destinations: %v", got, err)
	}
	// From here on, the imported workspace holds its own lock, and has the next latch turn.
	tx, done, err := k.f.st.BeginWorkspaceWrite(ctx, o.ws)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(done)
	defer release()
	if _, err = k.f.st.Pool.Exec(ctx, `DELETE FROM backup_key_latch_turns WHERE workspace_id=$1`, o.ws); err != nil {
		t.Fatal(err)
	}
	if _, err = k.f.st.Pool.Exec(ctx, `INSERT INTO backup_key_latch_turns(workspace_id,served_at) VALUES($1,clock_timestamp()) ON CONFLICT (workspace_id) DO UPDATE SET served_at=excluded.served_at`, k.ws); err != nil {
		t.Fatal(err)
	}
	// The pass that queues the rotated key's install and the one after the server reports it each
	// run with the imported keys there; the second latches the old key and revokes it.
	k.installed(t)
	began := time.Now()
	k.run(t, keySweep{})
	took := time.Since(began)
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	release()
	if state, _ := k.keyState(t, old.Id); state != "revoked" {
		t.Fatalf("in the pass, the other workspace's superseded key became %s, want revoked", state)
	}
	if users := k.aws.Users(awskeys.Path(k.ws.String())); len(users) != 1 || users[0] != minted.UserName {
		t.Fatalf("AWS has %v, want only the new key's user", users)
	}
	if n := k.activeKeys(t, o.ws, crafted.policy.DestinationID); n != imported {
		t.Fatalf("the imported destination has %d active keys, want all %d", n, imported)
	}
	t.Logf("with the imported workspace's lock held, the pass took %s", took)

	// The other workspace rotates again, and its server installs the new key. Then the imported
	// workspace's policy reports the generation its newest key waits for, so all its other keys
	// are superseded too. A pass latches at least a batch of them within that workspace's share,
	// and still latches the other workspace's key and revokes it; the passes after go on until
	// only the newest imported key is active.
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	again := k.rotated(t, d.Id, minted.Id)
	k.installed(t)
	crafted.reports(t, crafted.policy.Generation+1)
	began = time.Now()
	k.run(t, keySweep{})
	took = time.Since(began)
	left := k.activeKeys(t, o.ws, crafted.policy.DestinationID)
	if left > imported-1000 {
		t.Fatalf("the pass left %d of the imported keys active, want a batch latched", left)
	}
	if state, _ := k.keyState(t, minted.Id); state != "revoked" {
		t.Fatalf("in the pass that latched the imported keys, the other workspace's superseded key became %s, want revoked", state)
	}
	if users := k.aws.Users(awskeys.Path(k.ws.String())); len(users) != 1 || users[0] != again.UserName {
		t.Fatalf("AWS has %v, want only the newest key's user", users)
	}
	// Revocation tries the imported workspace's keys, whose users AWS doesn't have, for that
	// workspace's share, and goes on to the other's.
	var tried int
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_storage_keys WHERE workspace_id=$1 AND (state='revoked' OR attempts > 0)`, o.ws).Scan(&tried); err != nil {
		t.Fatal(err)
	}
	t.Logf("latching %d imported keys, trying to revoke %d of them and revoking the other workspace's key, the pass took %s", imported-left, tried, took)
	passes := 1
	// A batch a pass, as the first pass showed, latches them all in ten.
	for ; left > 1 && passes < (imported+999)/1000; passes++ {
		k.run(t, keySweep{})
		left = k.activeKeys(t, o.ws, crafted.policy.DestinationID)
	}
	if left != 1 {
		t.Fatalf("%d passes left %d of the imported keys active, want only the newest", passes, left)
	}
	if state, _ := k.keyState(t, newest); state != "active" {
		t.Fatalf("the newest imported key is %s", state)
	}
	t.Logf("the imported keys were all latched in %d passes", passes)
}

// A key-install claim reads the readiest workspace's turn and that workspace's key due longest,
// however many keys other workspaces have due: its plan reads a bounded number of rows with
// 2,000 keys due in one workspace and a rotated key's installs due in another. Keys an import
// brings due, with any install_next_at, queue their workspace no earlier than the import, behind
// workspaces already waiting.
func TestAKeyInstallClaimReadsABoundedNumberOfRows(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	old := d.Keys[0]
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	k.rotated(t, d.Id, old.Id)

	o := k.secondAccount(t)
	crafted := newReportingPolicy(t, k.f, k.b, o.ws, "Crafted")
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	listed, err := stablejson.Marshal([]map[string]any{{"policy": crafted.policy.ID.String(), "generation": crafted.policy.Generation}})
	if err != nil {
		t.Fatal(err)
	}
	const due = 2000
	var before time.Time
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err = k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,access_key_id,state,activated_at,encrypted_secret,installs,install_next_at)
		SELECT gen_random_uuid(),$1,$2,$3,$4,'server',$5,'astilba-due-'||g,'AKIADUE'||lpad(g::text,9,'0'),'active',clock_timestamp(),'\x00'::bytea,$6::jsonb,'2000-01-01'::timestamptz
		FROM generate_series(1,$7) g`, o.ws, account, crafted.policy.DestinationID, crafted.server, "astilba/"+o.ws.String()+"/", string(listed), due); err != nil {
		t.Fatal(err)
	}
	if _, err = k.f.st.Pool.Exec(ctx, `ANALYZE backup_storage_keys; ANALYZE backup_key_install_turns`); err != nil {
		t.Fatal(err)
	}
	var queued bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT ready_at >= $2 FROM backup_key_install_turns WHERE workspace_id=$1`, o.ws, before).Scan(&queued); err != nil || !queued {
		t.Fatalf("the keys an import brought due in 2000 queued their workspace before the import: %v", err)
	}

	// Both workspaces are ready; each claim in one transaction, whose now() stands still, takes
	// one of them, and neither claim's statements read more than a few rows.
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for range 2 {
		var plan []byte
		if err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, "TakeKeyInstallTurn"), []uuid.UUID{}).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		read := rowsRead(t, plan)
		taken, err := db.New(tx).TakeKeyInstallTurn(ctx, []uuid.UUID{})
		if err != nil {
			t.Fatal(err)
		}
		var claim []byte
		if err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, "ClaimTurnKeyInstall"), taken).Scan(&claim); err != nil {
			t.Fatal(err)
		}
		if read += rowsRead(t, claim); read > 20 {
			t.Fatalf("the claim read %.0f rows with %d keys due in another workspace:\n%s\n%s", read, due, plan, claim)
		}
	}
	var served bool
	if err = tx.QueryRow(ctx, `SELECT ready_at > now() FROM backup_key_install_turns WHERE workspace_id=$1`, o.ws).Scan(&served); err != nil || !served {
		t.Fatalf("neither claim took the workspace with %d keys due: %v", due, err)
	}
}

// A workspace's turn is brought forward by whatever brings a key due, but nothing moves it back
// when its keys stop being due, as when they are revoked or superseded. A claim that takes such a
// turn finds no key, puts its readiness right, and leaves the next claim to another workspace, so a
// stale turn costs one claim and can't hold the claim up.
func TestAStaleInstallTurnDoesntHoldUpTheClaim(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	k.rotated(t, d.Id, d.Keys[0].Id)

	o := k.secondAccount(t)
	crafted := newReportingPolicy(t, k.f, k.b, o.ws, "Crafted")
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	listed, err := stablejson.Marshal([]map[string]any{{"policy": crafted.policy.ID.String(), "generation": crafted.policy.Generation}})
	if err != nil {
		t.Fatal(err)
	}
	stale := uuid.New()
	if _, err = k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,access_key_id,state,activated_at,encrypted_secret,installs)
		VALUES($1,$2,$3,$4,$5,'server',$6,'astilba-stale','AKIASTALE0000000','active',clock_timestamp(),'\x00'::bytea,$7::jsonb)`,
		stale, o.ws, account, crafted.policy.DestinationID, crafted.server, "astilba/"+o.ws.String()+"/", string(listed)); err != nil {
		t.Fatal(err)
	}
	// The key is revoked, which leaves its workspace's turn ready, and the other workspace has a key
	// due, readied after it.
	if _, err = k.f.st.Pool.Exec(ctx, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() + interval '1 hour' WHERE id=$1`, stale); err != nil {
		t.Fatal(err)
	}
	if _, err = k.f.st.Pool.Exec(ctx, `UPDATE backup_storage_keys SET install_next_at=NULL WHERE workspace_id=$1 AND state='active' AND lists_installs`, k.ws); err != nil {
		t.Fatal(err)
	}
	if _, err = k.f.st.Pool.Exec(ctx, `INSERT INTO backup_key_install_turns(workspace_id,ready_at) VALUES($1,clock_timestamp()) ON CONFLICT (workspace_id) DO UPDATE SET ready_at=excluded.ready_at`, k.ws); err != nil {
		t.Fatal(err)
	}
	var keys int
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_storage_keys WHERE workspace_id=$1 AND state='active' AND lists_installs`, k.ws).Scan(&keys); err != nil || keys == 0 {
		t.Fatalf("the managed destination's key lists no installs: %v", err)
	}

	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if ws, key, err := claimKeyInstall(ctx, q); err != nil || ws != o.ws || key != nil {
		t.Fatalf("the first claim took %s %v, want the stale turn with no key: %v", ws, key, err)
	}
	var parked bool
	if err = tx.QueryRow(ctx, `SELECT ready_at = 'infinity' FROM backup_key_install_turns WHERE workspace_id=$1`, o.ws).Scan(&parked); err != nil || !parked {
		t.Fatalf("the stale turn wasn't put right: %v", err)
	}
	if ws, key, err := claimKeyInstall(ctx, q); err != nil || ws != k.ws || key == nil {
		t.Fatalf("the next claim took %s %v, want a key of workspace %s: %v", ws, key, k.ws, err)
	}
}

// A key brought due while a claim holds its workspace's turn keeps the workspace ready: the
// claim reads the workspace's keys only once it holds the turn, so a write it doesn't see waits
// for the turn and brings it forward after the claim has moved it on.
func TestAKeyBroughtDueDuringAClaimKeepsItsTurn(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	minted := k.rotated(t, d.Id, d.Keys[0].Id)
	// The workspace's key isn't due for an hour, but its turn says it's ready.
	if _, err := k.f.st.Pool.Exec(ctx, `UPDATE backup_storage_keys SET install_next_at=clock_timestamp() + interval '1 hour' WHERE workspace_id=$1 AND state='active' AND lists_installs`, k.ws); err != nil {
		t.Fatal(err)
	}
	if _, err := k.f.st.Pool.Exec(ctx, `UPDATE backup_key_install_turns SET ready_at=clock_timestamp() WHERE workspace_id=$1`, k.ws); err != nil {
		t.Fatal(err)
	}

	claim, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Rollback(ctx)
	q := db.New(claim)
	taken, err := q.TakeKeyInstallTurn(ctx, []uuid.UUID{})
	if err != nil || taken != k.ws {
		t.Fatalf("took %s, want workspace %s: %v", taken, k.ws, err)
	}
	// The key is brought due while the claim holds the turn; its write waits for the turn.
	write, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer write.Rollback(ctx)
	var pid int
	if err = write.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := write.Exec(ctx, `UPDATE backup_storage_keys SET install_next_at=NULL WHERE id=$1`, minted.Id)
		wrote <- err
	}()
	waitFor(t, "the write didn't wait for the turn", 10*time.Second, func() bool {
		var waiting bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT COALESCE(wait_event_type = 'Lock',false) FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	// The claim finds no key due, as the write hasn't committed, and moves the turn to the hour.
	if key, err := q.ClaimTurnKeyInstall(ctx, taken); err != nil || key != nil {
		t.Fatalf("the claim took %v, want none: %v", key, err)
	}
	if err = claim.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-wrote; err != nil {
		t.Fatal(err)
	}
	if err = write.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var ready bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT ready_at <= clock_timestamp() FROM backup_key_install_turns WHERE workspace_id=$1`, k.ws).Scan(&ready); err != nil || !ready {
		t.Fatalf("the key brought due during the claim left its workspace waiting: %v", err)
	}
	if ws, key, err := claimKeyInstall(ctx, k.f.st.Queries); err != nil || ws != k.ws || key == nil || *key != minted.Id {
		t.Fatalf("the next claim took %s %v, want key %s: %v", ws, key, minted.Id, err)
	}
}

// holdDestination holds a destination as a write does, until the returned func is called, so a
// re-mint look skips it and leaves its wakes.
func holdDestination(t *testing.T, k *keysFixture, destination uuid.UUID) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT FROM backup_destinations WHERE id=$1 FOR UPDATE`, destination); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	return func() { tx.Rollback(ctx) }
}

// claimKeyInstall claims as the key sweep does, in q's transaction: the readiest turn, then its
// workspace's key due longest.
func claimKeyInstall(ctx context.Context, q *db.Queries) (uuid.UUID, *uuid.UUID, error) {
	ws, err := q.TakeKeyInstallTurn(ctx, []uuid.UUID{})
	if err != nil {
		return uuid.Nil, nil, err
	}
	key, err := q.ClaimTurnKeyInstall(ctx, ws)
	return ws, key, err
}

// querySQL is the named query's statement from its query file, with its one parameter as sqlc
// numbers it.
func querySQL(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../../db/queries/backup_keys.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(raw), "-- name: "+name+" :one\n")
	if !found {
		t.Fatalf("the query file has no %s", name)
	}
	statement, _, _ := strings.Cut(rest, "\n-- name: ")
	lines := []string{}
	for line := range strings.SplitSeq(statement, "\n") {
		if !strings.HasPrefix(line, "--") {
			lines = append(lines, line)
		}
	}
	return strings.NewReplacer("@stalled_workspaces", "$1", "@workspace_id", "$1").Replace(strings.Join(lines, "\n"))
}

// rowsRead sums the rows each scan in an EXPLAIN ANALYZE plan read, over its loops.
func rowsRead(t *testing.T, raw []byte) float64 {
	t.Helper()
	type node struct {
		Type    string  `json:"Node Type"`
		Rows    float64 `json:"Actual Rows"`
		Loops   float64 `json:"Actual Loops"`
		Removed float64 `json:"Rows Removed by Filter"`
		Plans   []node  `json:"Plans"`
	}
	var plans []struct {
		Plan node `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("plan %s: %v", raw, err)
	}
	var sum func(n node) float64
	sum = func(n node) float64 {
		total := 0.0
		switch n.Type {
		case "Seq Scan", "Index Scan", "Index Only Scan", "Bitmap Heap Scan":
			total += (n.Rows + n.Removed) * n.Loops
		}
		for _, c := range n.Plans {
			total += sum(c)
		}
		return total
	}
	return sum(plans[0].Plan)
}

// A re-mint claim reads the readiest workspace's turn and that workspace's destination woken
// longest ago, with an index probe for each of its keys' states, however many destinations and
// keys other workspaces have: its plan reads a bounded number of rows with 2,000 destinations
// woken in another workspace, one of which has no active key and 9,990 it never activated, older
// than the one it did, and so does a claim in that workspace.
func TestARemintClaimReadsABoundedNumberOfRows(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)

	// The other workspace's managed destination, whose key is revoked and which has 9,990 older
	// keys it never activated, is copied 2,000 times, as an import could give it.
	o := k.secondAccount(t)
	crafted := newReportingPolicy(t, k.f, k.b, o.ws, "Crafted")
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	var od api.BackupDestination
	k.b.call("POST", o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": crafted.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": account}, 201, &od)
	const destinations, keys = 2000, 9990
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,revoked_at,created_at)
		SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-unused-'||g,'revoked',clock_timestamp(),k.created_at - interval '1 day'
		FROM backup_storage_keys k,generate_series(1,$2::int) g WHERE k.id=$1`, od.Keys[0].Id, keys); err != nil {
		t.Fatal(err)
	}
	k.exec(t, `UPDATE backup_storage_keys SET state='revoked',revoked_at=clock_timestamp() WHERE id=$1`, od.Keys[0].Id)
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_destinations
		SELECT (jsonb_populate_record(d,jsonb_build_object('id',gen_random_uuid()))).* FROM backup_destinations d,generate_series(1,$2::int) WHERE d.id=$1`,
		od.Id, destinations); err != nil {
		t.Fatal(err)
	}
	var woken int
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(DISTINCT destination_id) FROM backup_remint_wakes WHERE workspace_id=$1 AND wake_at <= clock_timestamp()`, o.ws).Scan(&woken); err != nil || woken <= destinations {
		t.Fatalf("the other workspace has %d destinations woken, want more than %d: %v", woken, destinations, err)
	}
	// The managed destination is woken, and its workspace is readiest.
	k.exec(t, `UPDATE backup_destinations SET remint_next_at=NULL WHERE id=$1`, d.Id)
	k.exec(t, `UPDATE backup_remint_turns SET ready_at=clock_timestamp() - interval '1 minute' WHERE workspace_id=$1`, k.ws)
	if _, err := k.f.st.Pool.Exec(ctx, `ANALYZE backup_destinations; ANALYZE backup_storage_keys; ANALYZE backup_remint_wakes; ANALYZE backup_remint_turns`); err != nil {
		t.Fatal(err)
	}

	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, want := range []uuid.UUID{k.ws, o.ws} {
		// The take moves the turn, so its plan is read in a savepoint that is then undone.
		explained, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var take []byte
		if err = explained.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, "TakeRemintTurn"), []uuid.UUID{}).Scan(&take); err != nil {
			t.Fatal(err)
		}
		if err = explained.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		taken, err := db.New(tx).TakeRemintTurn(ctx, []uuid.UUID{})
		if err != nil || taken != want {
			t.Fatalf("took %s, want workspace %s: %v", taken, want, err)
		}
		if _, err = db.New(tx).LockRemintTurn(ctx, taken); err != nil {
			t.Fatal(err)
		}
		var claim []byte
		if err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, "ClaimTurnRemint"), taken).Scan(&claim); err != nil {
			t.Fatal(err)
		}
		read := rowsRead(t, take) + rowsRead(t, claim)
		if read > 40 {
			t.Fatalf("the claim in workspace %s read %.0f rows:\n%s\n%s", taken, read, take, claim)
		}
		t.Logf("the claim in workspace %s read %.0f rows", taken, read)
	}
}

// A destination that needs no key is looked at once and parked until its key's rotation, rather
// than at every pass, and a change that could make it need one sooner, such as its account's
// rotation period, wakes it.
func TestAHealthyDestinationWaitsForItsRotation(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	parked := func(days int) {
		t.Helper()
		var wakes int
		var exact bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*),bool_and(w.wake_at = k.activated_at + make_interval(hours => 24 * $3::int))
			FROM backup_remint_wakes w JOIN backup_storage_keys k ON k.id=$2 WHERE w.destination_id=$1`, d.Id, d.Keys[0].Id, days).Scan(&wakes, &exact); err != nil || wakes != 1 || !exact {
			t.Fatalf("the destination has %d wakes, at its rotation in %d days %v: %v", wakes, days, exact, err)
		}
		var ready bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT ready_at > clock_timestamp() + interval '1 day' FROM backup_remint_turns WHERE workspace_id=$1`, k.ws).Scan(&ready); err != nil || !ready {
			t.Fatalf("the workspace's re-mint turn is still ready: %v", err)
		}
	}
	k.run(t, keySweep{})
	parked(90)
	// However often its writes wake it, the destination keeps only its earliest wake. A write
	// holds the destination meanwhile, so a pass that runs looks past it and leaves its wakes.
	held := holdDestination(t, k, d.Id)
	for _, days := range []int{31, 30, 31, 30} {
		k.exec(t, `UPDATE backup_storage_accounts SET key_rotation_days=$2 WHERE workspace_id=$1`, k.ws, days)
	}
	var wakes int
	var woken bool
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*),bool_and(wake_at <= clock_timestamp()) FROM backup_remint_wakes WHERE destination_id=$1`, d.Id).Scan(&wakes, &woken); err != nil || wakes != 1 || !woken {
		t.Fatalf("the destination has %d wakes, woken %v, want one now: %v", wakes, woken, err)
	}
	held()
	k.run(t, keySweep{})
	parked(30)
	k.b.call("PUT", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/key-rotation", map[string]int{"keyRotationDays": 60}, 200, nil)
	k.run(t, keySweep{})
	parked(60)
}

// A write that wakes a destination outside its workspace's write turn, such as the sweep's latch of
// every workspace's expired mints, doesn't wait on a turn a tenant's open transaction has woken:
// otherwise the latch, holding the expired key, and a revocation of its server, holding the turn
// and then revoking the key, would each wait on the other.
func TestAnOpenRevocationDoesntHoldUpTheExpiredMintLatch(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.run(t, keySweep{})
	var expired uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,mint_deadline)
		SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-expired','minting',clock_timestamp() - interval '1 minute'
		FROM backup_storage_keys k WHERE k.id=$1 RETURNING id`, d.Keys[0].Id).Scan(&expired); err != nil {
		t.Fatal(err)
	}
	// The destination isn't woken, so only the latch's and the revocation's wakes can wake it, and a
	// write holds it, so a pass that runs looks past it and leaves them.
	k.exec(t, `DELETE FROM backup_remint_wakes WHERE destination_id=$1`, d.Id)
	k.exec(t, `UPDATE backup_remint_turns SET ready_at=clock_timestamp() + interval '1 day' WHERE workspace_id=$1`, k.ws)
	defer holdDestination(t, k, d.Id)()
	revocation, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revocation.Rollback(ctx)
	if _, err = revocation.Exec(ctx, `UPDATE servers SET revoked=true WHERE workspace_id=$1 AND id=$2`, k.ws, k.first.server); err != nil {
		t.Fatal(err)
	}
	latch, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, err := k.f.st.Queries.LatchExpiredMintingKeys(latch)
	if err != nil || n != 1 {
		t.Fatalf("the latch latched %d expired keys while the revocation was open, want 1: %v", n, err)
	}
	// The revocation then goes on to its server's keys, and both its wake and the latch's keep the
	// destination woken.
	if _, err = revocation.Exec(ctx, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() WHERE workspace_id=$1 AND holder_server_id=$2 AND state IN ('minting','active')`, k.ws, k.first.server); err != nil {
		t.Fatal(err)
	}
	if err = revocation.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var wakes int
	var ready bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM backup_remint_wakes WHERE destination_id=$1),(SELECT ready_at <= clock_timestamp() FROM backup_remint_turns WHERE workspace_id=$2)`, d.Id, k.ws).Scan(&wakes, &ready); err != nil || wakes != 1 || !ready {
		t.Fatalf("the destination has %d wakes and its workspace's turn is ready %v, want one wake and a ready turn: %v", wakes, ready, err)
	}
}

// A workspace's write that holds its re-mint turn, as a commit settling many wakes does, holds up
// only that workspace's expired mints: the latch skips them, latches every other workspace's at
// once, and latches the held one's in a later pass.
func TestAHeldTurnHoldsUpOnlyItsOwnExpiredMints(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	o := k.secondAccount(t)
	other := newReportingPolicy(t, k.f, k.b, o.ws, "Other")
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	var od api.BackupDestination
	k.b.call("POST", o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": other.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": account}, 201, &od)
	k.run(t, keySweep{})
	expired := map[uuid.UUID]uuid.UUID{}
	for _, key := range []uuid.UUID{d.Keys[0].Id, od.Keys[0].Id} {
		var id, ws uuid.UUID
		if err := k.f.st.Pool.QueryRow(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,mint_deadline)
			SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-expired-'||k.workspace_id,'minting',clock_timestamp() - interval '1 minute'
			FROM backup_storage_keys k WHERE k.id=$1 RETURNING id,workspace_id`, key).Scan(&id, &ws); err != nil {
			t.Fatal(err)
		}
		expired[ws] = id
	}
	holder, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err = holder.Exec(ctx, `SELECT FROM backup_remint_turns WHERE workspace_id=$1 FOR UPDATE`, k.ws); err != nil {
		t.Fatal(err)
	}
	latch := func() int64 {
		t.Helper()
		latch, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := k.f.st.Queries.LatchExpiredMintingKeys(latch)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	state := func(ws uuid.UUID) string {
		t.Helper()
		var state string
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state FROM backup_storage_keys WHERE id=$1`, expired[ws]).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if n := latch(); n != 1 || state(o.ws) != "revoking" || state(k.ws) != "minting" {
		t.Fatalf("with one workspace's turn held the latch latched %d keys, the other's %s and the held one's %s", n, state(o.ws), state(k.ws))
	}
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := latch(); n != 1 || state(k.ws) != "revoking" {
		t.Fatalf("once the turn was free the latch latched %d keys, the held one's %s", n, state(k.ws))
	}

	// A write holding an expired key itself, as a revocation of its server does, holds up only
	// that key.
	for ws, key := range map[uuid.UUID]uuid.UUID{k.ws: d.Keys[0].Id, o.ws: od.Keys[0].Id} {
		var id uuid.UUID
		if err := k.f.st.Pool.QueryRow(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,mint_deadline)
			SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-expired-again-'||k.workspace_id,'minting',clock_timestamp() - interval '1 minute'
			FROM backup_storage_keys k WHERE k.id=$1 RETURNING id`, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		expired[ws] = id
	}
	revocation, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revocation.Rollback(ctx)
	if _, err = revocation.Exec(ctx, `SELECT FROM backup_storage_keys WHERE id=$1 FOR UPDATE`, expired[o.ws]); err != nil {
		t.Fatal(err)
	}
	if n := latch(); n != 1 || state(k.ws) != "revoking" || state(o.ws) != "minting" {
		t.Fatalf("with one workspace's key held the latch latched %d keys, the other's %s and the held one's %s", n, state(k.ws), state(o.ws))
	}
	if err = revocation.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := latch(); n != 1 || state(o.ws) != "revoking" {
		t.Fatalf("once the key was free the latch latched %d keys, the held one's %s", n, state(o.ws))
	}
}

// A look that a workspace's held lock holds up runs out of its workspace's share rather than the
// pass's, and its turn has already moved behind every workspace waiting, so the next workspace's
// destination is still looked at in that pass, and the held one is in the next.
func TestAHeldUpRemintLookCostsOnlyItsWorkspacesTurn(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	o := k.secondAccount(t)
	other := newReportingPolicy(t, k.f, k.b, o.ws, "Other")
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	var od api.BackupDestination
	k.b.call("POST", o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": other.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": account}, 201, &od)
	k.run(t, keySweep{})

	// Both owners ask for a new key; the first workspace's turn is readiest, and its destination's
	// wake is held by a write.
	k.exec(t, `UPDATE backup_destinations SET rekey_requested_at=clock_timestamp() WHERE id = ANY($1)`, []uuid.UUID{d.Id, od.Id})
	k.exec(t, `UPDATE backup_remint_turns SET ready_at=clock_timestamp() - CASE WHEN workspace_id=$1 THEN interval '2 minutes' ELSE interval '1 minute' END WHERE workspace_id = ANY($2)`, k.ws, []uuid.UUID{k.ws, o.ws})
	holder, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx)
	if _, err = holder.Exec(ctx, `SELECT FROM backup_remint_wakes WHERE destination_id=$1 FOR UPDATE`, d.Id); err != nil {
		t.Fatal(err)
	}
	queued := func(destination uuid.UUID) bool {
		t.Helper()
		var queued bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM river_job WHERE kind='platform_backup_remint_v1' AND args->>'destination' = $1::text)`, destination).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		return queued
	}
	k.run(t, keySweep{})
	if !queued(od.Id) || queued(d.Id) {
		t.Fatalf("the other workspace's re-mint queued %v and the held one's %v, want only the other's", queued(od.Id), queued(d.Id))
	}
	var moved bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT ready_at > clock_timestamp() - interval '1 minute' FROM backup_remint_turns WHERE workspace_id=$1`, k.ws).Scan(&moved); err != nil || !moved {
		t.Fatalf("the held workspace's turn is still at the head of the queue: %v", err)
	}
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	k.run(t, keySweep{})
	if !queued(d.Id) {
		t.Fatal("the held destination's re-mint wasn't queued once its write ended")
	}
}

// The latch of expired mints takes at most 1,000 keys a statement, those whose deadline passed
// longest ago first, so however many a restart left, each pass makes progress within its part.
func TestTheExpiredMintLatchTakesTheOldestThousandAtATime(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.run(t, keySweep{})
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,mint_deadline)
		SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-expired-'||g,'minting',clock_timestamp() - make_interval(mins => g)
		FROM backup_storage_keys k,generate_series(1,1001) g WHERE k.id=$1`, d.Keys[0].Id); err != nil {
		t.Fatal(err)
	}
	newest := func() string {
		t.Helper()
		var state string
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state FROM backup_storage_keys WHERE user_name='astilba-expired-1'`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	for _, want := range []int64{1000, 1} {
		latch, cancel := context.WithTimeout(ctx, 5*time.Second)
		n, err := k.f.st.Queries.LatchExpiredMintingKeys(latch)
		cancel()
		if err != nil || n != want {
			t.Fatalf("the latch latched %d expired keys, want %d: %v", n, want, err)
		}
		if state := newest(); want == 1000 && state != "minting" || want == 1 && state != "revoking" {
			t.Fatalf("after latching %d keys the most recently expired one is %s", n, state)
		}
	}
}
