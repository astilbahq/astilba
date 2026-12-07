package integration

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/portability"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// seedEndedNetworkCommands adds ended network commands for a host, older than anything else in the
// workspace, as a long-lived workspace accumulates them. Each copies a real one.
func seedEndedNetworkCommands(t *testing.T, f *fixture, ws, server uuid.UUID, count int) {
	t.Helper()
	tag, err := f.st.Pool.Exec(context.Background(), `INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,created_at)
SELECT n.id,o.workspace_id,o.server_id,o.environment_id,o.generation,gen_random_uuid(),jsonb_set(o.command,'{id}',to_jsonb(n.id::text)),o.kind,o.state,o.report_sequence,now()-interval '1 day'-n.i*interval '1 second'
FROM (SELECT * FROM execution_operations WHERE workspace_id=$1 AND server_id=$2 AND kind='network' AND state IN ('succeeded','failed','cancelled') ORDER BY created_at LIMIT 1) o
CROSS JOIN (SELECT gen_random_uuid() AS id,i FROM generate_series(1,$3::int) i) n`, ws, server, count)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != int64(count) {
		t.Fatalf("seeded %d ended commands, want %d", tag.RowsAffected(), count)
	}
}

// Operation rows are permanent, and a workspace's recovery snapshot and export used to carry every
// one of them, so a long-lived workspace passed the archive's 10,000 record limit and could no
// longer deploy across hosts or export. They carry the history recovery needs and the history the
// app lists, so both still work, and the imported workspace lists the same operations.
func TestLongOperationHistoryKeepsCrossHostDeploymentAndExport(t *testing.T) {
	g := newRevokedGroup(t, 2)
	a, b := g.hosts[0], g.hosts[1]
	e := g.primaryEnvironment(t, a)
	seedEndedNetworkCommands(t, g.f, g.ws, a.id, 10050)

	g.applied(t, &e, g.place(t, &e, a.id, b.id))
	if g.runtimeUnits(t, b.id) != 1 {
		t.Fatal("the cross-host deployment did not place the instance")
	}

	passphrase := "long history archive passphrase"
	var encrypted api.WorkspaceArchive
	g.b.call("POST", g.base+"/export", map[string]string{"passphrase": passphrase}, 200, &encrypted)
	plain, err := portability.Open(g.ctx, passphrase, encrypted.Archive)
	if err != nil {
		t.Fatal(err)
	}
	clear(plain)
	destination := setup(t)
	owner := destination.browser(t)
	owner.login("owner@example.test", destination.password)
	owner.call("POST", "/api/v1/workspaces/import", map[string]any{"archive": encrypted.Archive, "passphrase": passphrase}, 201, nil)

	listed := func(b *browser) []uuid.UUID {
		var operations []api.Operation
		b.call("GET", g.base+"/operations", nil, 200, &operations)
		ids := []uuid.UUID{}
		for _, operation := range operations {
			ids = append(ids, operation.Id)
		}
		// Operations started together list in either order.
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		return ids
	}
	if source, imported := listed(g.b), listed(owner); len(source) != 100 || !slices.Equal(source, imported) {
		t.Fatalf("the imported workspace lists %d operations, not the source's %d", len(imported), len(source))
	}
	if kept := claimCounter(t, destination, `SELECT count(*) FROM execution_operations WHERE workspace_id=$1`, g.ws); kept > 1000 {
		t.Fatalf("the export carried %d operations", kept)
	}
}

// A recovery base sealed before snapshots were bounded carries every operation. Recovery still
// reads one, and restores the history it carries to a database that lacks it.
func TestRecoveryReadsABaseCapturedBeforeHistoryWasBounded(t *testing.T) {
	var seeded []uuid.UUID
	r := newClaimRecoveryCaptured(t, 7, func(ctx context.Context, tx pgx.Tx, ws uuid.UUID) ([]byte, error) {
		// What CaptureRecovery wrote before it was bounded: every row of every archived table, in
		// the format of its time.
		archive, _, err := portability.InspectRecovery(ctx, tx, ws)
		if err != nil {
			return nil, err
		}
		archive.Recovery = nil
		return stablejson.Marshal(archive)
	}, func(f *fixture, _ *browser, ws, _ uuid.UUID) {
		server := claimUUID(t, f, `SELECT server_id FROM execution_operations WHERE workspace_id=$1 AND kind='visual' LIMIT 1`, ws)
		network := api.ExecutionCommand{Id: uuid.New(), ServerId: server, Generation: 1, Kind: "network", Action: "inspect", ResourceId: uuid.New(), PlanHash: "seeded", Network: claimMessage(t, map[string]string{"action": "identify"})}
		if _, err := f.st.Pool.Exec(context.Background(), `INSERT INTO execution_operations(id,workspace_id,server_id,generation,request_key,command,kind,state,report_sequence,created_at) VALUES($1,$2,$3,1,$4,$5,'network','failed',1,now()-interval '2 days')`, network.Id, ws, server, uuid.New(), claimBytes(t, network)); err != nil {
			t.Fatal(err)
		}
		seeded = append(seeded, network.Id)
		seedEndedNetworkCommands(t, f, ws, server, 300)
		rows, err := f.st.Pool.Query(context.Background(), `SELECT id FROM execution_operations WHERE workspace_id=$1 AND kind='network' AND id<>$2`, ws, network.Id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err = rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			seeded = append(seeded, id)
		}
	})
	// The backup being recovered predates that history.
	if _, err := r.f.st.Pool.Exec(r.ctx, `DELETE FROM execution_operations WHERE id=ANY($1)`, seeded); err != nil {
		t.Fatal(err)
	}
	r.recoverAll(t, r.exports(t, claimExport{}))
	if got := claimCounter(t, r.f, `SELECT count(*) FROM execution_operations WHERE id=ANY($1)`, seeded); got != int64(len(seeded)) {
		t.Fatalf("recovery restored %d of the %d operations the base carries", got, len(seeded))
	}
}

// A base's applied history is mostly random identifiers, which compress poorly, so a busy
// workspace's window can fit the archive's limits and still not seal. The deployment then shortens
// the window by how far the envelope overflowed and seals again, rather than failing.
func TestCrossHostDeploymentShortensAWindowThatDoesNotSeal(t *testing.T) {
	g := newRevokedGroup(t, 2)
	a, b := g.hosts[0], g.hosts[1]
	e := g.primaryEnvironment(t, a)
	g.applied(t, &e, g.place(t, &e, a.id, b.id))
	env := uuid.MustParse(path.Base(e.path))
	var plan uuid.UUID
	if err := g.f.st.Pool.QueryRow(g.ctx, `SELECT o.runtime_plan_id FROM environments e JOIN execution_operations o ON o.id=e.runtime_operation_id WHERE e.id=$1`, env).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	// Configuration that random content keeps from compressing, which a shorter window doesn't
	// shrink: the environment's newest 50 revisions. A window scaled down by the overflow leaves it
	// whole, so the shorter window must fit with it.
	if _, err := g.f.st.Pool.Exec(g.ctx, `INSERT INTO specification_revisions(workspace_id,environment_id,id,author_id,specification,content_hash,created_at)
SELECT r.workspace_id,r.environment_id,gen_random_uuid(),r.author_id,jsonb_build_object('version',1,'filler',f.text),decode(md5(f.text),'hex'),now()-interval '1 day'+i*interval '1 second'
FROM specification_revisions r JOIN environments e ON e.workspace_id=r.workspace_id AND e.draft_revision_id=r.id, generate_series(1,50) i,
LATERAL (SELECT string_agg(md5(random()::text||i||j),'') AS text FROM generate_series(1,250) j) f WHERE e.id=$1`, env); err != nil {
		t.Fatal(err)
	}
	// Each change is a command of its own, recorded and ended inside the window. The trigger would
	// date their end now, as for rows that arrive ended, so it is off while they are written.
	tx, err := g.f.st.Pool.Begin(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(g.ctx)
	if _, err = tx.Exec(g.ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(g.ctx, `INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,runtime_outcome,runtime_plan_id,created_at,runtime_recorded_at,ended_at)
SELECT n.id,p.workspace_id,$2,p.environment_id,(SELECT max(generation) FROM execution_operations WHERE environment_id=p.environment_id)+i,gen_random_uuid(),jsonb_build_object('id',n.id,'planHash',md5(random()::text)),
	'visual','succeeded',1,'applied',p.id,t,t,t
FROM visual_plans p, (SELECT gen_random_uuid() AS id,i FROM generate_series(1,9500) i) n, LATERAL (SELECT now()-interval '30 days'+i*interval '1 second' AS t) at WHERE p.id=$1`, plan, a.id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(g.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.f.st.Pool.Exec(g.ctx, `UPDATE environments SET execution_generation=(SELECT max(generation) FROM execution_operations WHERE environment_id=$1) WHERE id=$1`, env); err != nil {
		t.Fatal(err)
	}
	// Every fit a root records is logged, so the test sees each base that didn't fit.
	if _, err := g.f.st.Pool.Exec(g.ctx, `CREATE TABLE recovery_fit_log(n serial PRIMARY KEY, parent_id uuid NOT NULL, fit jsonb);
CREATE FUNCTION log_recovery_fit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO recovery_fit_log(parent_id,fit) VALUES (NEW.id,NEW.recovery_fit); RETURN NULL; END $$;
CREATE TRIGGER log_recovery_fit AFTER UPDATE OF recovery_fit ON cross_host_operations FOR EACH ROW WHEN (OLD.recovery_fit IS DISTINCT FROM NEW.recovery_fit) EXECUTE FUNCTION log_recovery_fit()`); err != nil {
		t.Fatal(err)
	}
	fits := func(parent uuid.UUID) []string {
		t.Helper()
		rows, err := g.f.st.Pool.Query(g.ctx, `SELECT COALESCE(fit::text,'') FROM recovery_fit_log WHERE parent_id=$1 ORDER BY n`, parent)
		if err != nil {
			t.Fatal(err)
		}
		logged, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return logged
	}
	deployed := func(op api.Operation) {
		t.Helper()
		if state := g.finished(t, op.Id); state != "succeeded" {
			_, note := g.operationState(t, op.Id)
			t.Fatalf("apply ended %s: %s", state, note)
		}
		g.networkReady(t)
	}
	window := func() time.Duration {
		t.Helper()
		var seconds int64
		if err := g.f.st.Pool.QueryRow(g.ctx, `SELECT extract(epoch FROM captured_at-window_start)::bigint FROM recovery_bases WHERE workspace_id=$1 ORDER BY captured_at DESC LIMIT 1`, g.ws).Scan(&seconds); err != nil {
			t.Fatal(err)
		}
		return time.Duration(seconds) * time.Second
	}

	// The first base doesn't fit. Its pass records what it measured and ends, and each pass after
	// it seals the shorter window the measures so far fit, one capture in each, until one fits.
	op := g.apply(t, &e, g.reviewed(t, &e, g.place(t, &e, a.id, b.id)))
	deployed(op)
	if w := window(); w >= 30*24*time.Hour || w <= 0 {
		t.Fatal("the deployment's base kept a window that couldn't seal: ", w)
	}
	logged := fits(op.Id)
	if n := len(logged); n < 2 || n > 3 || logged[n-1] != "" {
		t.Fatalf("the root recorded %q, not one or two bases that didn't fit and then its sealed base", logged)
	}
	for i, fit := range logged[:len(logged)-1] {
		var measured []map[string]int
		if json.Unmarshal([]byte(fit), &measured) != nil || len(measured) != i+1 {
			t.Fatalf("the root recorded %q, not a measure more at each pass", logged)
		}
	}
	last := logged[len(logged)-2]

	// A pass that measured a base and then stopped, its process with it, leaves the measures with
	// the root: here those that led the last root to its base. The next pass, on restarted workers,
	// seals the window they fit at once.
	status := g.reviewed(t, &e, g.place(t, &e, a.id, b.id))
	if err := g.f.execution.Stop(g.ctx); err != nil {
		t.Fatal(err)
	}
	op = g.apply(t, &e, status)
	if _, err := g.f.st.Pool.Exec(g.ctx, `UPDATE cross_host_operations SET recovery_fit=$2::jsonb WHERE id=$1`, op.Id, last); err != nil {
		t.Fatal(err)
	}
	if err := g.f.execution.Start(g.ctx); err != nil {
		t.Fatal(err)
	}
	deployed(op)
	if logged := fits(op.Id); len(logged) != 2 || logged[1] != "" {
		t.Fatalf("after its restart the root recorded %q, not the seeded measures and then its sealed base", logged)
	}
	if w := window(); w >= 30*24*time.Hour || w <= 0 {
		t.Fatal("the restarted deployment's base kept a window that couldn't seal: ", w)
	}

	// A root whose base has overflowed as often as it may be sealed is refused before any host
	// effect, rather than shortened again. Two measures that say tens of thousands of changes fit
	// leave the next window holding all of them, which overflows a third time.
	status = g.reviewed(t, &e, g.place(t, &e, a.id, b.id))
	if err := g.f.execution.Stop(g.ctx); err != nil {
		t.Fatal(err)
	}
	op = g.apply(t, &e, status)
	seeded := fmt.Sprintf(`[{"bytes": %d, "changes": 100000}, {"bytes": %d, "changes": 99999}]`, deployment.RecoveryEnvelopeLimit+2, deployment.RecoveryEnvelopeLimit+1)
	if _, err := g.f.st.Pool.Exec(g.ctx, `UPDATE cross_host_operations SET recovery_fit=$2::jsonb WHERE id=$1`, op.Id, seeded); err != nil {
		t.Fatal(err)
	}
	if err := g.f.execution.Start(g.ctx); err != nil {
		t.Fatal(err)
	}
	if state := g.finished(t, op.Id); state != "failed" {
		t.Fatalf("a root at its last seal ended %s", state)
	}
	if _, note := g.operationState(t, op.Id); !strings.Contains(note, "exceeds the supported checkpoint limits") {
		t.Fatalf("a root at its last seal failed with %q", note)
	}
	if logged := fits(op.Id); len(logged) != 1 {
		t.Fatalf("a refused root recorded %q, not its seeded measures alone", logged)
	}
}

// A recovery base used to carry every operation that applied a runtime, so a workspace with
// enough deployments reached the archive's record limit and its cross-host deployments stopped. A
// base now carries a window of applied history: changes older than 90 days stay out, and when the
// window's own changes don't fit, the window starts later, so a busy workspace keeps a base.
func TestBusyWorkspaceStaysWithinTheArchiveLimits(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	var project api.Project
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects", map[string]string{"name": "Busy"}, 201, &project)
	var environment api.Environment
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Web"}, 201, &environment)
	_, in, _ := enrollment(t, f, b, ws, "deployment")
	if _, err := f.execution.Enroll(ctx, acknowledging(in), "test"); err != nil {
		t.Fatal(err)
	}
	plan := uuid.New()
	unit, resolve := claimUUID(t, f, `SELECT id FROM deployment_units WHERE workspace_id=$1 AND environment_id=$2`, ws, environment.Id), uuid.New()
	if _, err := f.st.Pool.Exec(ctx, `INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence) VALUES($1,$2,$3,$4,1,$5,'{}','visual','succeeded',1)`, resolve, ws, in.ServerId, environment.Id, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `INSERT INTO visual_requests(id,workspace_id,server_id,environment_id,unit_id,revision_id,operation_id,candidate) VALUES($1,$2,$3,$4,$5,$6,$7,'{}')`, plan, ws, in.ServerId, environment.Id, unit, environment.DraftRevisionId, resolve); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `INSERT INTO visual_plans(id,workspace_id,environment_id,plan) VALUES($1,$2,$3,'{}')`, plan, ws, environment.Id); err != nil {
		t.Fatal(err)
	}
	// applied seeds count deployments that each applied a runtime and ended age ago, a millisecond
	// apart. The trigger would date their end now, as for a row that arrives ended, so it is off
	// while they are written.
	applied := func(count int, age time.Duration) {
		t.Helper()
		tx, err := f.st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,runtime_outcome,runtime_plan_id,created_at,runtime_recorded_at,ended_at)
SELECT gen_random_uuid(),$1,$2,$3,COALESCE((SELECT max(generation) FROM execution_operations WHERE environment_id=$3),0)+i,gen_random_uuid(),'{}','visual','succeeded',1,'applied',$4,t,t,t
FROM generate_series(1,$5::int) i, LATERAL (SELECT now()-$6::interval+i*interval '1 millisecond' AS t) at`, ws, in.ServerId, environment.Id, plan, count, age.String()); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	capture := func() (portability.RecoveryCapture, portability.Archive) {
		t.Helper()
		tx, err := f.st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		captured, err := portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, portability.AllChanges)
		if err != nil {
			t.Fatal("the workspace no longer fits a recovery base: ", err)
		}
		archive, err := portability.DecodeRecovery(captured.Raw)
		if err != nil {
			t.Fatal("the recovery base doesn't read back: ", err)
		}
		return captured, archive
	}
	day := 24 * time.Hour
	// A change recorded half a day before the window opens may have committed after it did, so
	// the window counts it, and starts from the one before.
	applied(9000, 120*day)
	applied(1, 100*day)
	applied(1, 90*day+12*time.Hour)
	applied(2000, 10*day)
	captured, archive := capture()
	if window := captured.CapturedAt.Sub(captured.WindowStart); window != portability.RecoveryWindowTarget {
		t.Fatal("a workspace whose history fits got a shorter window: ", window)
	}
	ledger := archive.Recovery.Applied
	if len(ledger) != 2002 || ledger[0].Generation != 9002 || ledger[1].Generation != 9003 {
		t.Fatalf("the base carries %d applied changes from generation %d, not the 2,002 from the change before the window opened", len(ledger), ledger[0].Generation)
	}
	if archive.Recovery.Environments[0].Floor != 9002 || len(archive.Tables["execution_operations"]) > 200 {
		t.Fatal("the base carries applied history as operation rows, or starts it at the wrong change")
	}

	applied(12000, 5*day)
	captured, archive = capture()
	if window := captured.CapturedAt.Sub(captured.WindowStart); window >= 6*day || window <= 0 {
		t.Fatal("a busy workspace's window didn't shrink to the changes that fit: ", window)
	}
	if records := archive.Recovery.Records(); records < 8000 || records > 10000 {
		t.Fatalf("the shortened window holds %d records", records)
	}
	// A base that can hold no change from the last day would start its window after its capture;
	// it is refused rather than sealed unreadable.
	applied(1, time.Hour)
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, 0); !errors.Is(err, portability.ErrArchive) {
		t.Fatal("a window starting after its capture was sealed: ", err)
	}
	tx.Rollback(ctx)
	passphrase := "busy workspace archive passphrase"
	var encrypted api.WorkspaceArchive
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/export", map[string]string{"passphrase": passphrase}, 200, &encrypted)
}

// A recovery keeps the applied history it took from a base without the rows, and later bases carry
// it, so a second recovery, from a backup taken inside the first one's gap, still finds that
// backup's runtime. The database's own origin reads it too.
func TestRecoveredHistoryTravelsInLaterBases(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	var project api.Project
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects", map[string]string{"name": "Recovered"}, 201, &project)
	var environment api.Environment
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Web"}, 201, &environment)
	plan := uuid.New()
	kept := portability.AppliedEntry{Environment: environment.Id, Operation: uuid.New(), Generation: 7, Identity: "v2:" + strings.Repeat("ab", 32), Outcome: "applied", RuntimePlan: &plan, State: "succeeded", Sequence: 1, RecordedAt: time.Now().Add(-10 * 24 * time.Hour).UTC().Truncate(time.Microsecond), Exact: true}
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = portability.StoreRecoveredHistory(ctx, tx, ws, &portability.RecoveryHistory{Applied: []portability.AppliedEntry{kept}}); err != nil {
		t.Fatal(err)
	}
	captured, err := portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, portability.AllChanges)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := portability.DecodeRecovery(captured.Raw)
	if err != nil {
		t.Fatal(err)
	}
	carries := func(entries []portability.AppliedEntry) bool {
		want, _ := stablejson.Marshal(kept)
		return slices.ContainsFunc(entries, func(e portability.AppliedEntry) bool {
			got, _ := stablejson.Marshal(e)
			return bytes.Equal(got, want)
		})
	}
	if !carries(archive.Recovery.Applied) {
		t.Fatal("a later base left out the applied history a recovery kept without its row")
	}
	inspected, _, err := portability.InspectRecovery(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if !carries(inspected.Recovery.Applied) {
		t.Fatal("the database's own applied history left out what a recovery kept")
	}
}

// A coordinated backup is a cross-host root that records no runtime, so a base names each one
// that ended inside its window in its settled list. Frequent backups shorten the window to fit,
// as frequent deployments do, rather than refusing the base.
func TestFrequentCoordinatedBackupsShortenTheWindow(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	var project api.Project
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects", map[string]string{"name": "Backed up"}, 201, &project)
	var environment api.Environment
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Web"}, 201, &environment)
	_, in, _ := enrollment(t, f, b, ws, "deployment")
	if _, err := f.execution.Enroll(ctx, in, "test"); err != nil {
		t.Fatal(err)
	}
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// Ended ten minutes apart over the last 80 days, as hourly backups of six environments would.
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,created_at,ended_at)
SELECT gen_random_uuid(),$1,$2,$3,i,gen_random_uuid(),'{}','crosshost','succeeded',0,t,t
FROM generate_series(1,11000) i, LATERAL (SELECT now()-interval '80 days'+i*interval '10 minutes' AS t) at`, ws, in.ServerId, environment.Id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role = origin`); err != nil {
		t.Fatal(err)
	}
	captured, err := portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, portability.AllChanges)
	if err != nil {
		t.Fatal("frequent coordinated backups refused the base: ", err)
	}
	archive, err := portability.DecodeRecovery(captured.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if window := captured.CapturedAt.Sub(captured.WindowStart); window >= 80*24*time.Hour || len(archive.Recovery.Settled) < 5000 {
		t.Fatalf("the window covers %s with %d settled roots", window, len(archive.Recovery.Settled))
	}
}

// The coordinator captures a recovery base on every cross-host root, in up to six passes and
// three seals, and each pass reads the window's applied history. It used to read every runtime
// change the workspace ever made to find each environment's floor and the window's cut, so the
// cost grew with the workspace's age. It now reads the changes near the window, and looks up each
// environment's floor once: a workspace with a hundred times the older history, and a hundred
// times the applied history an earlier recovery kept from long ago, costs a capture nothing more.
func TestRecoveryCaptureReadsOnlyTheWindow(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	var project api.Project
	b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects", map[string]string{"name": "Long-lived"}, 201, &project)
	environments, plans := []uuid.UUID{}, []uuid.UUID{}
	for _, name := range []string{"Web", "Worker", "Jobs"} {
		var environment api.Environment
		b.call("POST", "/api/v1/workspaces/"+ws.String()+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": name}, 201, &environment)
		environments, plans = append(environments, environment.Id), append(plans, uuid.New())
	}
	_, in, _ := enrollment(t, f, b, ws, "deployment")
	if _, err := f.execution.Enroll(ctx, acknowledging(in), "test"); err != nil {
		t.Fatal(err)
	}
	// seed writes history as the times trigger would have dated it, with the trigger and the
	// plans' requests left out.
	seed := func(statement string, args ...any) {
		t.Helper()
		tx, err := f.st.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"execution_operations", "recovered_runtime_history"} {
			if _, err = f.st.Pool.Exec(ctx, `ANALYZE `+table); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(`INSERT INTO visual_plans(id,workspace_id,environment_id,plan) SELECT p,$1,e,'{}' FROM unnest($2::uuid[],$3::uuid[]) x(e,p)`, ws, environments, plans)
	// The last month: twenty deployments in each environment, and the host's network commands.
	const recent = 20
	seed(`INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,alert_observed,runtime_outcome,runtime_plan_id,runtime_recorded_at,created_at,ended_at)
SELECT gen_random_uuid(),$1,$2,($3::uuid[])[1+i%3],1000000+i,gen_random_uuid(),'{"visual":{"action":"deploy"}}','visual','succeeded',1,true,'applied',($4::uuid[])[1+i%3],at+interval '1 minute',at,at+interval '1 minute'
FROM generate_series(1,$5::int) i, LATERAL (SELECT now()-interval '30 days'+i*interval '1 hour' AS at) t`, ws, in.ServerId, environments, plans, 3*recent)
	seed(`INSERT INTO execution_operations(id,workspace_id,server_id,generation,request_key,command,kind,state,report_sequence,alert_observed,created_at,ended_at)
SELECT gen_random_uuid(),$1,$2,2000000+i,gen_random_uuid(),'{"network":{"action":"configure"}}','network','succeeded',1,true,at,at+interval '1 minute'
FROM generate_series(1,300) i, LATERAL (SELECT now()-interval '10 days'+i*interval '30 minutes' AS at) t`, ws, in.ServerId)
	// older seeds the operations numbered from to through, of a hundred thousand three minutes apart
	// that ended a hundred days ago: a quarter of them deployments that each applied a runtime, with
	// the generations they took. A recovery kept an entry for each of those changes, as it keeps its
	// base's whole ledger, and the database has their rows. It also kept, five months ago and after
	// every older change, the entries numbered from first to last of three thousand without their
	// rows, in the first two environments.
	const old, kept = 100000, 3000
	older := func(from, to, first, last int) {
		t.Helper()
		seed(`INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence,alert_observed,runtime_outcome,runtime_plan_id,runtime_recorded_at,created_at,ended_at)
SELECT gen_random_uuid(),$1,$2,CASE WHEN kind<>'network' THEN env END,i,gen_random_uuid(),
	CASE kind WHEN 'network' THEN '{"network":{"action":"configure"}}' WHEN 'visual' THEN '{"visual":{"action":"deploy"}}' ELSE '{}' END::jsonb,
	kind,state,1,true,CASE WHEN applied THEN 'applied' END,CASE WHEN applied THEN plan END,CASE WHEN applied THEN at+interval '1 minute' END,at,at+interval '1 minute'
FROM generate_series($5::int,$6::int) i,
	LATERAL (SELECT ($3::uuid[])[1+i%3] AS env,($4::uuid[])[1+i%3] AS plan,(ARRAY['network','visual','backup','pipeline'])[1+i/3%4] AS kind,(ARRAY['succeeded','failed','cancelled'])[1+i/12%3] AS state,
		now()-interval '100 days'-($7::int-i)*interval '3 minutes' AS at) k,
	LATERAL (SELECT kind='visual' AND state='succeeded' AS applied) a`, ws, in.ServerId, environments, plans, from, to, old)
		seed(`INSERT INTO recovered_runtime_history(workspace_id,operation_id,environment_id,generation,recorded_at,entry)
SELECT $1,op,env,500000+i,at,jsonb_build_object('environment',env,'operation',op,'generation',500000+i,'identity','v2:'||repeat('ab',32),'outcome','applied','runtimePlan',plan,
	'revision',NULL,'planHash','','state','succeeded','sequence',1,'controller',0,'recordedAt',at,'exact',true)
FROM generate_series($4::int,$5::int) i, LATERAL (SELECT gen_random_uuid() AS op,($2::uuid[])[1+i%3] AS env,($3::uuid[])[1+i%3] AS plan,now()-interval '150 days'+i*interval '1 second' AS at) k
WHERE i%3<>2`, ws, environments, plans, first, last)
		seed(`INSERT INTO recovered_runtime_history(workspace_id,operation_id,environment_id,generation,recorded_at,entry)
SELECT o.workspace_id,o.id,o.environment_id,o.generation,o.runtime_recorded_at,jsonb_build_object('environment',o.environment_id,'operation',o.id,'generation',o.generation,'identity','v2:'||repeat('ab',32),
	'outcome','applied','runtimePlan',o.runtime_plan_id,'revision',NULL,'planHash','','state','succeeded','sequence',1,'controller',0,'recordedAt',o.runtime_recorded_at,'exact',true)
FROM execution_operations o WHERE o.workspace_id=$1 AND o.runtime_outcome IS NOT NULL AND o.generation BETWEEN $2 AND $3`, ws, from, to)
	}
	// capture captures a base on one connection, as a coordinator captures one pass after another,
	// and counts the rows and index entries it read from the operations and the applied history
	// recoveries kept, by relation.
	conn, err := f.st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	capture := func() (int64, map[string]int64, portability.Archive) {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		read := func() map[string]int64 {
			rows, err := tx.Query(ctx, `SELECT c.relname,pg_stat_get_xact_tuples_returned(c.oid) FROM pg_class c
WHERE c.oid IN ('execution_operations'::regclass,'recovered_runtime_history'::regclass)
	OR c.oid IN (SELECT indexrelid FROM pg_index WHERE indrelid IN ('execution_operations'::regclass,'recovered_runtime_history'::regclass))`)
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int64{}
			for rows.Next() {
				var relation string
				var n int64
				if err = rows.Scan(&relation, &n); err != nil {
					t.Fatal(err)
				}
				counts[relation] = n
			}
			if err = rows.Err(); err != nil {
				t.Fatal(err)
			}
			return counts
		}
		before := read()
		captured, err := portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, portability.AllChanges)
		if err != nil {
			t.Fatal(err)
		}
		total, counts := int64(0), read()
		for relation, n := range counts {
			if counts[relation] = n - before[relation]; counts[relation] == 0 {
				delete(counts, relation)
			}
			total += counts[relation]
		}
		archive, err := portability.DecodeRecovery(captured.Raw)
		if err != nil {
			t.Fatal(err)
		}
		if window := captured.CapturedAt.Sub(captured.WindowStart); window != portability.RecoveryWindowTarget {
			t.Fatal("the window is shorter than its target: ", window)
		}
		// The first two environments' floors are the newest entry the recovery kept for each without
		// its row: 500000+i for the largest i with i%3 equal to the environment's index. The third's
		// is its newest older deployment. The ledger is the floor and the month's deployments.
		floors := map[uuid.UUID]int64{}
		for _, e := range archive.Recovery.Environments {
			floors[e.Environment] = e.Floor
		}
		for i, env := range environments {
			want := int64(500000 + kept - (kept-i)%3)
			if i == 2 {
				want = claimCounter(t, f, `SELECT max(generation) FROM execution_operations WHERE workspace_id=$1 AND environment_id=$2 AND runtime_outcome IS NOT NULL AND generation<1000000`, ws, env)
			}
			if floors[env] != want {
				t.Fatalf("environment %d starts its history at generation %d, not %d, the change it had when the window opened", i, floors[env], want)
			}
		}
		if len(archive.Recovery.Applied) != 3*recent+len(environments) {
			t.Fatalf("the base carries %d applied changes, not the %d deployments inside the window and each environment's floor", len(archive.Recovery.Applied), 3*recent)
		}
		return total, counts, archive
	}
	// A thousand older operations and three hundred kept entries without rows, then the rest, each
	// part older than the last.
	older(old-999, old, kept-299, kept)
	little, littleCounts, _ := capture()
	older(1, old-1000, 1, kept-300)
	long, longCounts, _ := capture()
	if long > little {
		t.Fatalf("a capture read %d rows and index entries with %d older operations and %d older entries (%v), and %d with %d and %d (%v)", little, 1000, 300, littleCounts, long, old, kept, longCounts)
	}
	// The window's cut, the floors and the ledger each read the window's changes, and the floors
	// and the ledger each environment's floor: the applied history read is a few times the
	// window's, where the hundred thousand older operations hold over eight thousand older changes.
	// It stays so as a coordinator captures again and again on one connection.
	window := int64(3*recent + len(environments))
	for range 6 {
		_, counts, _ := capture()
		history := int64(0)
		for relation, n := range counts {
			if strings.HasPrefix(relation, "execution_operations_applied_") || strings.HasPrefix(relation, "recovered_runtime_history") {
				history += n
			}
		}
		if history > 5*window {
			t.Fatalf("a capture read %d entries of applied history, more than five times the %d inside its window and at its floors: %v", history, window, counts)
		}
	}
	t.Logf("a capture read %d rows and index entries with %d older operations, and %d with %d: %v", little, 1000, long, old, longCounts)
}
