package integration

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// revocationPair is a second workspace with its own storage account and server, so the fixture's
// workspace and it each have keys to revoke.
type revocationPair struct {
	o       secondAccount
	server  uuid.UUID
	account uuid.UUID
}

func (k *keysFixture) revocationPair(t *testing.T) revocationPair {
	t.Helper()
	o := k.secondAccount(t)
	other := newReportingPolicy(t, k.f, k.b, o.ws, "Other")
	p := revocationPair{o: o, server: other.server}
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&p.account); err != nil {
		t.Fatal(err)
	}
	return p
}

// latchedPair is a managed destination in each workspace and its active key, which latch latches
// for revocation, as a revocation of its server would, with the destinations' re-mints parked for
// a day so a pass only revokes. The fixture's workspace's turn comes first.
type latchedPair struct {
	destinations [2]uuid.UUID
	keys         [2]api.BackupStorageKey
}

// paired makes the pair's destinations, the fixture's workspace's first, with their keys active.
func (k *keysFixture) paired(t *testing.T, p revocationPair) *latchedPair {
	t.Helper()
	var d, od api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.b.call("POST", p.o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": p.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": p.account}, 201, &od)
	return &latchedPair{destinations: [2]uuid.UUID{d.Id, od.Id}, keys: [2]api.BackupStorageKey{d.Keys[0], od.Keys[0]}}
}

// latched makes the pair's destinations and latches their keys.
func (k *keysFixture) latched(t *testing.T, p revocationPair) *latchedPair {
	t.Helper()
	l := k.paired(t, p)
	k.latch(t, p, l)
	return l
}

// again re-mints the pair's destinations, whose keys are revoked, giving each a new active key.
func (k *keysFixture) again(t *testing.T, l *latchedPair) {
	t.Helper()
	k.exec(t, `UPDATE backup_destinations SET remint_next_at=NULL WHERE id = ANY($1)`, l.destinations[:])
	k.run(t, keySweep{})
	for i, destination := range l.destinations {
		waitFor(t, "the destination got no new key", 30*time.Second, func() bool {
			var id uuid.UUID
			var user string
			err := k.f.st.Pool.QueryRow(context.Background(), `SELECT id,user_name FROM backup_storage_keys WHERE destination_id=$1 AND purpose='server' AND state='active'`, destination).Scan(&id, &user)
			if errors.Is(err, pgx.ErrNoRows) {
				return false
			} else if err != nil {
				t.Fatal(err)
			}
			l.keys[i] = api.BackupStorageKey{Id: id, UserName: user}
			return true
		})
	}
}

func (k *keysFixture) latch(t *testing.T, p revocationPair, l *latchedPair) {
	t.Helper()
	k.exec(t, `UPDATE backup_destinations SET remint_next_at=clock_timestamp() + interval '1 day' WHERE id = ANY($1)`, l.destinations[:])
	k.exec(t, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() WHERE id = ANY($1)`, []uuid.UUID{l.keys[0].Id, l.keys[1].Id})
	k.exec(t, `UPDATE backup_key_revocation_turns SET ready_at=clock_timestamp() - CASE WHEN workspace_id=$1 THEN interval '2 minutes' ELSE interval '1 minute' END WHERE workspace_id = ANY($2)`, k.ws, []uuid.UUID{k.ws, p.o.ws})
}

// atAWS is whether AWS still has the user under ws's path.
func (k *keysFixture) atAWS(ws uuid.UUID, user string) bool {
	return slices.Contains(k.aws.Users(awskeys.Path(ws.String())), user)
}

// A workspace can hold its own write lock for seconds, through an export, a burst of writes or a
// sweep's long item, while one of its keys is the first due. Recording what AWS answered for that
// key used to wait for the lock without bound, so no other workspace's key was revoked in the pass,
// which could run past its job's time. Now the wait costs only that workspace's share: the other
// workspace's key is revoked in the same pass, and the held key, which AWS has revoked, keeps its
// claim, so a later pass asks AWS again and records it. This holds whether the lock is held through
// the process's write turn or by another process holding the workspace's row.
func TestAWorkspaceHoldingItsLockCantStopAnotherWorkspacesRevocation(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	p := k.revocationPair(t)
	holds := []struct {
		name string
		hold func() func()
	}{
		{"its write turn", func() func() {
			_, done, err := k.f.st.BeginWorkspaceWrite(ctx, k.ws)
			if err != nil {
				t.Fatal(err)
			}
			return done
		}},
		{"its row", func() func() {
			tx, err := k.f.st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `SELECT FROM workspaces WHERE id=$1 FOR UPDATE`, k.ws); err != nil {
				tx.Rollback(ctx)
				t.Fatal(err)
			}
			return func() { tx.Rollback(ctx) }
		}},
	}
	var l *latchedPair
	for i, h := range holds {
		if i == 0 {
			l = k.paired(t, p)
		} else {
			k.again(t, l)
		}
		held, free := l.keys[0], l.keys[1]
		// No pass may run between the latch and the hold, which the latch's writes, needing the row,
		// can't be made under: one would revoke both keys. With the workers stopped from the latch
		// until the lock is held, every pass that finds the keys due finds it held, each timed by its
		// job: one waiting when the workers stopped, such as the minute's periodic one, which the
		// restarted workers' start-up sweep is taken for, or else that start-up sweep. The re-mints
		// and passes the test's writes asked for have finished first, so none runs once the workers
		// restart, where it could wait on the held lock or ask for another pass.
		k.idle(t)
		start := stopWorkers(t, k.f)
		k.latch(t, p, l)
		var last int64
		var waiting []int64
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT coalesce(max(id),0),coalesce(array_agg(id) FILTER (WHERE kind=$1 AND finalized_at IS NULL),'{}') FROM river_job`, keySweep{}.Kind()).Scan(&last, &waiting); err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(h.hold())
		defer release()
		start()
		release()
		var passes int
		var took time.Duration
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*),coalesce(max(finalized_at - attempted_at),'0') FROM river_job WHERE kind=$1 AND (id > $2 OR id = ANY($3)) AND state='completed'`, keySweep{}.Kind(), last, waiting).Scan(&passes, &took); err != nil || passes == 0 {
			t.Fatalf("with %s held, no pass ran: %v", h.name, err)
		}
		t.Logf("with %s held, the longest of %d passes took %s", h.name, passes, took)
		if state, _ := k.keyState(t, free.Id); state != "revoked" || k.atAWS(p.o.ws, free.UserName) {
			t.Fatalf("with %s held, the other workspace's key is %s, at AWS %v; want revoked", h.name, state, k.atAWS(p.o.ws, free.UserName))
		}
		var state string
		var attempts int
		var claimed bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT state,attempts,next_attempt_at > clock_timestamp() FROM backup_storage_keys WHERE id=$1`, held.Id).Scan(&state, &attempts, &claimed); err != nil {
			t.Fatal(err)
		}
		if state != "revoking" || attempts != 0 || !claimed || k.atAWS(k.ws, held.UserName) {
			t.Fatalf("with %s held, its key is %s after %d attempts, claimed %v, at AWS %v; want revoking and claimed, gone from AWS", h.name, state, attempts, claimed, k.atAWS(k.ws, held.UserName))
		}
		if took > 9*time.Second {
			t.Fatalf("with %s held, the pass took %s, near its job's time", h.name, took)
		}
		// The claim's delay has passed: the next pass asks AWS again, which has no such user, and
		// records the key revoked.
		k.exec(t, `UPDATE backup_storage_keys SET next_attempt_at=now() WHERE id=$1`, held.Id)
		k.run(t, keySweep{})
		if state, _ := k.keyState(t, held.Id); state != "revoked" {
			t.Fatalf("once %s was free, its key is %s, want revoked", h.name, state)
		}
	}
}

// dueKeys gives ws n found users to revoke, due since 2000, as an account check or an import can.
func (k *keysFixture) dueKeys(t *testing.T, ws, account uuid.UUID, n int) {
	t.Helper()
	if _, err := k.f.st.Pool.Exec(context.Background(), `INSERT INTO backup_storage_keys(id,workspace_id,account_id,purpose,user_name,found_tags,state,next_attempt_at)
		SELECT gen_random_uuid(),$1,$2,'found','astilba-found-'||g,'{}'::jsonb,'revoking','2000-01-01'::timestamptz
		FROM generate_series(1,$3::int) g`, ws, account, n); err != nil {
		t.Fatal(err)
	}
}

// takeRevocation claims as the key sweep does, in q's transaction: the readiest turn, then its
// workspace's key due longest. The key is uuid.Nil when the turn had none to take.
func takeRevocation(ctx context.Context, q *db.Queries) (uuid.UUID, uuid.UUID, error) {
	ws, err := q.TakeRevocationTurn(ctx, []uuid.UUID{})
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if _, err = q.LockRevocationTurn(ctx, ws); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	k, err := q.ClaimTurnRevocation(ctx, ws)
	if errors.Is(err, pgx.ErrNoRows) {
		return ws, uuid.Nil, nil
	}
	return ws, k.ID, err
}

// One workspace can have thousands of keys due, as an import's superseded keys or an account
// check's found users are, which came due before another workspace's key. Revocation used to take
// keys in the order they came due across the platform, so the other workspace waited for every
// one of them. Now each workspace with a key due has one claimed before any has a second, so the
// other workspace's key is the second claimed and is revoked in the next pass.
func TestManyDueKeysDelayAnotherWorkspacesRevocationByOneTurn(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	p := k.revocationPair(t)
	// From the keys brought due to the claims below, no pass may run: one would take the turns the
	// claims are meant to, and the sweep runs every minute, and whenever work asks for it. The
	// other workspace's first check has run first, so the restarted workers run only the pass the
	// test asserts on.
	k.idle(t)
	start := stopWorkers(t, k.f)
	k.dueKeys(t, p.o.ws, p.account, 2000)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.exec(t, `UPDATE backup_destinations SET remint_next_at=clock_timestamp() + interval '1 day' WHERE id=$1`, d.Id)
	k.exec(t, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() WHERE id=$1`, d.Keys[0].Id)
	var first bool
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT (SELECT ready_at FROM backup_key_revocation_turns WHERE workspace_id=$1) < (SELECT ready_at FROM backup_key_revocation_turns WHERE workspace_id=$2)`, p.o.ws, k.ws).Scan(&first); err != nil || !first {
		t.Fatalf("the workspace with 2,000 keys due isn't first in line: %v", err)
	}

	// Claims in one transaction, whose now() stands still, take the workspace with 2,000 keys
	// due, then the other, then none: a turn once served waits behind those already waiting.
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	for turn, want := range []uuid.UUID{p.o.ws, k.ws} {
		ws, key, err := takeRevocation(ctx, q)
		if err != nil || ws != want || key == uuid.Nil {
			t.Fatalf("turn %d took key %s of %s, want one of %s: %v", turn, key, ws, want, err)
		}
		if turn == 1 && key != d.Keys[0].Id {
			t.Fatalf("the second turn took key %s, want %s", key, d.Keys[0].Id)
		}
	}
	if _, err = q.TakeRevocationTurn(ctx, []uuid.UUID{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a third claim in the same instant took a turn: %v", err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// The next pass, the restarted workers' start-up sweep, or one waiting that it is taken for,
	// revokes the key, and the other workspace's found users in what is left of their share.
	start()
	if state, _ := k.keyState(t, d.Keys[0].Id); state != "revoked" || k.atAWS(k.ws, d.Keys[0].UserName) {
		t.Fatalf("the key behind 2,000 others is %s, want revoked", state)
	}
	var revoked int
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_storage_keys WHERE workspace_id=$1 AND state='revoked'`, p.o.ws).Scan(&revoked); err != nil || revoked == 0 {
		t.Fatalf("the pass revoked none of the other workspace's found users: %v", err)
	}
	t.Logf("the pass revoked %d of the 2,000 found users", revoked)
}

// A revocation claim reads the readiest workspace's turn and that workspace's key due longest,
// however many keys any workspace has due: its plan reads a bounded number of rows with 2,000 keys
// due in another workspace, and 2,000 there latched while minting, which can't be revoked until
// their mint deadline has passed and are passed by without being read. Keys an import brings due,
// with any next attempt, queue their workspace no earlier than the import, and a stalled
// workspace's turn is passed by, not its keys.
func TestARevocationClaimReadsABoundedNumberOfRows(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	p := k.revocationPair(t)
	// No pass may run from here on: one would take the turns and keys the claims below are meant
	// to. The test ends with the workers stopped.
	stopWorkers(t, k.f)
	var od api.BackupDestination
	k.b.call("POST", p.o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": p.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": p.account}, 201, &od)
	var before time.Time
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	k.dueKeys(t, p.o.ws, p.account, 2000)
	const minting = 2000
	if _, err := k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,state,mint_deadline,next_attempt_at)
		SELECT gen_random_uuid(),k.workspace_id,k.account_id,k.destination_id,k.holder_server_id,'server',k.scope,'astilba-minting-'||g,'revoking',clock_timestamp() + interval '1 hour','2000-01-01'::timestamptz
		FROM backup_storage_keys k,generate_series(1,$2::int) g WHERE k.id=$1`, od.Keys[0].Id, minting); err != nil {
		t.Fatal(err)
	}
	var early int
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_storage_keys WHERE workspace_id=$1 AND state='revoking' AND activated_at IS NULL AND purpose='server' AND next_attempt_at < mint_deadline + interval '5 minutes'`, p.o.ws).Scan(&early); err != nil || early != 0 {
		t.Fatalf("%d keys latched while minting are due before their mint could have ended: %v", early, err)
	}
	var queued bool
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT ready_at >= $2 FROM backup_key_revocation_turns WHERE workspace_id=$1`, p.o.ws, before).Scan(&queued); err != nil || !queued {
		t.Fatalf("keys brought due in 2000 queued their workspace before they were: %v", err)
	}
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.exec(t, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() WHERE id=$1`, d.Keys[0].Id)
	if _, err := k.f.st.Pool.Exec(ctx, `ANALYZE backup_storage_keys; ANALYZE backup_key_revocation_turns`); err != nil {
		t.Fatal(err)
	}

	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	read := func(name string, arg any) float64 {
		t.Helper()
		// The statements move turns and claim keys, so a plan is read in a savepoint then undone.
		explained, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer explained.Rollback(ctx)
		var plan []byte
		if err = explained.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, name), arg).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		return rowsRead(t, plan)
	}
	for _, want := range []uuid.UUID{p.o.ws, k.ws} {
		rows := read("TakeRevocationTurn", []uuid.UUID{})
		ws, err := q.TakeRevocationTurn(ctx, []uuid.UUID{})
		if err != nil || ws != want {
			t.Fatalf("took %s, want workspace %s: %v", ws, want, err)
		}
		if _, err = q.LockRevocationTurn(ctx, ws); err != nil {
			t.Fatal(err)
		}
		if rows += read("ClaimTurnRevocation", ws); rows > 20 {
			t.Fatalf("the claim in workspace %s read %.0f rows", ws, rows)
		}
		t.Logf("the claim in workspace %s read %.0f rows", ws, rows)
		if _, err = q.ClaimTurnRevocation(ctx, ws); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// With the found users no longer due, the workspace's only keys come due when their mint
	// deadline has passed; a claim in its turn reads none of them, takes nothing and moves the
	// turn to then.
	k.exec(t, `UPDATE backup_storage_keys SET next_attempt_at=clock_timestamp() + interval '1 day' WHERE workspace_id=$1 AND purpose='found'`, p.o.ws)
	k.exec(t, `UPDATE backup_key_revocation_turns SET ready_at=clock_timestamp() - interval '1 day' WHERE workspace_id=$1`, p.o.ws)
	tx, err = k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q = db.New(tx)
	if _, err = q.LockRevocationTurn(ctx, p.o.ws); err != nil {
		t.Fatal(err)
	}
	if rows := read("ClaimTurnRevocation", p.o.ws); rows > 20 {
		t.Fatalf("a claim among keys latched while minting read %.0f rows", rows)
	}
	if _, err = q.ClaimTurnRevocation(ctx, p.o.ws); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a claim took a key latched while minting: %v", err)
	}
	var parked bool
	if err = tx.QueryRow(ctx, `SELECT ready_at > clock_timestamp() + interval '1 hour' FROM backup_key_revocation_turns WHERE workspace_id=$1`, p.o.ws).Scan(&parked); err != nil || !parked {
		t.Fatalf("the turn wasn't moved to the mints' deadline: %v", err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// A stalled workspace sits out by its turn, whatever keys it has due.
	k.exec(t, `UPDATE backup_storage_keys SET next_attempt_at='2000-01-01' WHERE workspace_id=$1 AND purpose='found'`, p.o.ws)
	tx, err = k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var plan []byte
	if err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+querySQL(t, "TakeRevocationTurn"), []uuid.UUID{p.o.ws}).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if rows := rowsRead(t, plan); rows > 10 {
		t.Fatalf("a claim with a workspace stalled read %.0f rows:\n%s", rows, plan)
	}
}

// A key brought due while a claim holds its workspace's turn keeps the workspace ready: the claim
// reads the workspace's keys only once it holds the turn, and the write brings the turn forward as
// it commits, so it waits for the claim and does so after the claim has moved the turn on.
func TestAKeyLatchedDuringARevocationClaimKeepsItsTurn(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	// No pass may run from here on: one would take the turn the claims below are meant to, or
	// revoke the key before the last of them. The test ends with the workers stopped.
	stopWorkers(t, k.f)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.exec(t, `UPDATE backup_destinations SET remint_next_at=clock_timestamp() + interval '1 day' WHERE id=$1`, d.Id)
	// The workspace has no key due, but its turn says it's ready.
	k.exec(t, `UPDATE backup_key_revocation_turns SET ready_at=clock_timestamp() WHERE workspace_id=$1`, k.ws)

	claim, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Rollback(ctx)
	q := db.New(claim)
	taken, err := q.TakeRevocationTurn(ctx, []uuid.UUID{})
	if err != nil || taken != k.ws {
		t.Fatalf("took %s, want workspace %s: %v", taken, k.ws, err)
	}
	if _, err = q.LockRevocationTurn(ctx, taken); err != nil {
		t.Fatal(err)
	}
	// The key is latched while the claim holds the turn; its commit waits for the turn.
	write, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer write.Rollback(ctx)
	var pid int
	if err = write.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err = write.Exec(ctx, `UPDATE backup_storage_keys SET state='revoking',next_attempt_at=clock_timestamp() WHERE id=$1`, d.Keys[0].Id); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() { wrote <- write.Commit(ctx) }()
	waitFor(t, "the write's commit didn't wait for the turn", 10*time.Second, func() bool {
		var waiting bool
		if err := k.f.st.Pool.QueryRow(ctx, `SELECT COALESCE(wait_event_type = 'Lock',false) FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	// The claim finds no key due, as the write hasn't committed, and parks the turn.
	if _, err := q.ClaimTurnRevocation(ctx, taken); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the claim took a key: %v", err)
	}
	if err = claim.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-wrote; err != nil {
		t.Fatal(err)
	}
	var ready bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT ready_at <= clock_timestamp() FROM backup_key_revocation_turns WHERE workspace_id=$1`, k.ws).Scan(&ready); err != nil || !ready {
		t.Fatalf("the key latched during the claim left its workspace waiting: %v", err)
	}
	if _, key, err := takeRevocation(ctx, k.f.st.Queries); err != nil || key != d.Keys[0].Id {
		t.Fatalf("the next claim took %s, want key %s: %v", key, d.Keys[0].Id, err)
	}
}

// A workspace's write that holds its revocation turn, as a commit bringing many keys due does,
// holds up only that workspace's expired mints: the latch skips them, latches every other
// workspace's at once, and never waits on the turn as it commits.
func TestAHeldRevocationTurnHoldsUpOnlyItsOwnExpiredMints(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	p := k.revocationPair(t)
	// No pass may run from here on: its latching would latch the expired mints the test latches.
	// The test ends with the workers stopped.
	stopWorkers(t, k.f)
	var d, od api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.b.call("POST", p.o.base+"/backup-destinations", map[string]any{"name": "Managed", "kind": "s3", "serverId": p.server, "root": "", "endpoint": "", "bucket": "managed-backups", "region": "eu-west-2", "accountId": p.account}, 201, &od)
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
	if _, err = holder.Exec(ctx, `SELECT FROM backup_key_revocation_turns WHERE workspace_id=$1 FOR UPDATE`, k.ws); err != nil {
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
	if n := latch(); n != 1 {
		t.Fatalf("with one workspace's revocation turn held the latch latched %d keys, want 1", n)
	}
	if state, _ := k.keyState(t, expired[p.o.ws]); state != "revoking" {
		t.Fatalf("the other workspace's expired key is %s", state)
	}
	if state, _ := k.keyState(t, expired[k.ws]); state != "minting" {
		t.Fatalf("the held workspace's expired key is %s", state)
	}
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := latch(); n != 1 {
		t.Fatalf("once the turn was free the latch latched %d keys, want 1", n)
	}
	var ready bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT ready_at <= clock_timestamp() + interval '6 minutes' FROM backup_key_revocation_turns WHERE workspace_id=$1`, k.ws).Scan(&ready); err != nil || !ready {
		t.Fatalf("the latched key didn't bring its workspace's turn forward to when it can be revoked: %v", err)
	}
}

// A mint's deadline can't be stored so late that adding to it fails, as one from an archive could
// be: latching such a key would fail the statement that latches every workspace's ended restores.
func TestAMintDeadlineNearTheLargestTimeIsRefused(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	_, err := k.f.st.Pool.Exec(context.Background(), `UPDATE backup_storage_keys SET mint_deadline='294276-12-31T23:57:00Z' WHERE id=$1`, d.Keys[0].Id)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23514" || pg.ConstraintName != "backup_storage_keys_mint_deadline_bounded" {
		t.Fatalf("a mint deadline near the largest time was stored: %v", err)
	}
}

// A workspace whose AWS account answers slowly can take its whole share of revocation's part of
// the pass, and no more. Revocation keeps at least execution.KeyRevocationLeast of every pass
// however long the other parts take, so the test runs it alone, with no sweep running, under that
// much. The workspace whose turn
// comes first answers shortly before its ask is cut and then holds its own lock, so recording the
// answer waits out its time too. A key is claimed only with at least a second left to ask AWS, so
// the next workspace's key is revoked although its account takes that whole second to answer, and
// a third workspace's key, whose turn comes with less than that left, isn't claimed.
func TestASlowWorkspaceLeavesTheNextItsTimeToAskAWS(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	p := k.revocationPair(t)
	third := k.workspaceAccount(t, "Third")
	k.idle(t)
	if err := k.f.execution.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	l := k.latched(t, p)
	var account, last uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, third.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	k.dueKeys(t, third.ws, account, 1)
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_keys WHERE workspace_id=$1 AND purpose='found'`, third.ws).Scan(&last); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []time.Time
	k.aws.Before(func(action string) {
		if action != "PutUserPolicy" {
			return
		}
		mu.Lock()
		asked = append(asked, time.Now())
		n := len(asked)
		mu.Unlock()
		switch n {
		case 1:
			time.Sleep(1500 * time.Millisecond)
		case 2:
			time.Sleep(time.Second)
		}
	})
	t.Cleanup(func() { k.aws.Before(nil) })
	_, done, err := k.f.st.BeginWorkspaceWrite(ctx, k.ws)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(done)
	defer release()
	pass, cancel := context.WithTimeout(ctx, execution.KeyRevocationLeast)
	defer cancel()
	began := time.Now()
	if err := k.f.execution.RevokeDueKeys(pass); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	release()
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 {
		t.Fatalf("AWS was asked to revoke %d keys, want the first two workspaces'", len(asked))
	}
	// The slow workspace took most of its 2.5 s share: 1.5 s and more to ask, and half a second
	// waiting to record the answer.
	if gap := asked[1].Sub(asked[0]); gap < 2*time.Second {
		t.Fatalf("the next workspace was asked %s after the slow one, so the slow one didn't take its share", gap)
	}
	if took > execution.KeyRevocationLeast+100*time.Millisecond {
		t.Fatalf("revocation took %s of its %s", took, execution.KeyRevocationLeast)
	}
	if state, _ := k.keyState(t, l.keys[1].Id); state != "revoked" {
		t.Fatalf("the next workspace's key is %s, want revoked", state)
	}
	if state, _ := k.keyState(t, l.keys[0].Id); state != "revoking" || k.atAWS(k.ws, l.keys[0].UserName) {
		t.Fatalf("the slow workspace's key is %s, at AWS %v; want revoking, gone from AWS", state, k.atAWS(k.ws, l.keys[0].UserName))
	}
	var due bool
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT state='revoking' AND next_attempt_at < clock_timestamp() FROM backup_storage_keys WHERE id=$1`, last).Scan(&due); err != nil || !due {
		t.Fatalf("the third workspace's key was claimed with too little of the pass left to ask AWS: %v", err)
	}
}
