package integration

import (
	"context"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/google/uuid"
)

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
	// From here on no pass may run: one would take the turns the claims below are meant to, and
	// the sweep runs every minute, and again whenever its client is elected.
	stopWorkers(t, k.f)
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
	// From here on no pass may run: its own latch would take the expired key this test's does.
	stopWorkers(t, k.f)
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
	// From here on no pass may run: its own latch would take the expired keys this test's does.
	stopWorkers(t, k.f)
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
	// wake is held by a write. Until the write holds it, no pass may run: asking readies both
	// destinations, and one would claim the first before it is held.
	start := stopWorkers(t, k.f)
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
	start()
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
	// From here on no pass may run: its own latch would take keys this test's latches count.
	stopWorkers(t, k.f)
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
