package agent

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/astilbahq/astilba/services/platform/internal/upgrade"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Upgrades share the ingress, journal and command stream with an unrelated unit.
// None of them may disturb that unit or hold back later commands on the host. Each
// test below runs its journeys on a host of its own, so the tests can run in
// separate lanes, and ends with the same checks of that unit and of later work.

// The fault points an upgrade's prepare passes. Restarted at one, the agent ends
// the prepare failed, and return serves the old database again.
var upgradePreparationFaults = []string{"upgrade-admitted", "upgrade-preflight", "upgrade-preflight-clients-checked", "upgrade-quiesce-effect", "upgrade-isolate-effect", "upgrade-backup-effect", "upgrade-restore-effect"}

// The fault points an upgrade's cutover passes. Restarted at one, the agent keeps
// the new-write boundary, refuses a return that would lose writes, and reconcile
// finishes the cutover.
var upgradeCutoverFaults = []string{"upgrade-database-effect", "upgrade-routes-effect", "upgrade-writers-effect"}

// The supported journeys start from a retired PostgreSQL 17 release, as a database
// not yet updated in place does. The first source goes through the application
// release journey, so the upgrade quiesces the writer a protected release left. A
// plan made before plans recorded their target still finishes on the 18.4 it was
// reviewed with.
func TestNativeSupportedMajorUpgrades(t *testing.T) {
	h := newNativeUpgradeHost(t)
	retired := retiredPostgres17(t)
	nativeUpgradeJourney(t, h.engine, []upgradeJourney{{"complete", "", retired.Image, domain.PostgresImage}, {"legacy_plan", "", retired.Image, ""}}, h.source(true), h.next)
	h.undisturbed(t)
}

// With them, PLAT-654: a prepare that stops waiting for a writer's stop, which Docker carries on
// with, returns to a running writer.
func TestNativeInterruptedUpgradePreparationReturns(t *testing.T) {
	h := newNativeUpgradeHost(t)
	journeys := append(interruptedUpgrades(upgradePreparationFaults), upgradeJourney{"abandoned_stop", abandonedStop, domain.Postgres17Image, domain.PostgresImage})
	nativeUpgradeJourney(t, h.engine, journeys, h.source(false), h.next)
	h.undisturbed(t)
}

// abandonedStop is the journey whose prepare is cancelled once Docker has its stop of a writer,
// which Docker carries on with.
const abandonedStop = "abandoned-stop"

func TestNativeInterruptedUpgradeCutoverReconciles(t *testing.T) {
	h := newNativeUpgradeHost(t)
	nativeUpgradeJourney(t, h.engine, interruptedUpgrades(upgradeCutoverFaults), h.source(false), h.next)
	h.undisturbed(t)
}

// A host whose unrelated unit has three replicas, a database holding a record and
// a TCP route to it.
type nativeUpgradeHost struct {
	*nativeVisualFixture
	first       deployment.Plan
	databaseURL string
}

func newNativeUpgradeHost(t *testing.T) *nativeUpgradeHost {
	t.Helper()
	f := newNativeVisualFixture(t)
	ctx := context.Background()
	first, firstSecrets := f.plan("first", true)
	first.Specification.Applications[0].Replicas = 3
	first.PrepareInstances(deployment.Plan{})
	first = f.resolve(t, first.WithHash())
	f.finish(t, f.command("deploy", first, firstSecrets))
	f.request(t, "first.example.test", "v1")
	database := first.Specification.Applications[1]
	startup, cancelStartup := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelStartup()
	if err := f.engine.waitPostgresStartup(startup, deployment.UnitName(database.ID), database.Postgres.Username, database.Postgres.Database); err != nil {
		t.Fatal(err)
	}
	databaseURL := url.URL{Scheme: "postgres", Host: "127.0.0.1:15432", Path: "/app", User: url.UserPassword("app", firstSecrets[database.Postgres.PasswordSecretVersionID.String()]), RawQuery: "sslmode=disable"}
	db, err := pgx.Connect(ctx, databaseURL.String())
	if err != nil {
		t.Fatal("TCP route did not connect to PostgreSQL")
	}
	if _, err = db.Exec(ctx, "CREATE TABLE fixture(value text); INSERT INTO fixture VALUES ('data-survived')"); err != nil {
		t.Fatal(err)
	}
	db.Close(ctx)
	return &nativeUpgradeHost{nativeVisualFixture: f, first: first, databaseURL: databaseURL.String()}
}

// Deploys each journey's source unit from the given PostgreSQL image, with only its
// HTTP route. With release, the first source goes through the application release
// journey before its upgrade; every other source routes to two replicas, so an
// upgrade publishes routes while the pool it routes to is stopped.
func (h *nativeUpgradeHost) source(release bool) func(*testing.T, string) (deployment.Plan, map[string]string) {
	releaseVerified := !release
	return func(t *testing.T, image string) (deployment.Plan, map[string]string) {
		p, secrets := h.plan("upgrade-"+uuid.NewString(), true)
		p.Specification.Routes = p.Specification.Routes[:1]
		p.Specification.Applications[1].Source.Image = &image
		p.Specification.Applications[1].Mounts[0].Target = domain.PostgresMount(image)
		if releaseVerified {
			p.Specification.Applications[0].Replicas = 2
			p.PrepareInstances(deployment.Plan{})
		}
		p = p.WithHash()
		if !releaseVerified {
			p.Specification.Applications[0].Command = []string{"sh", "-c", `mkdir -p /tmp/www/cgi-bin; printf ready > /tmp/www/health; printf '%s' "$VALUE" > /tmp/www/index.html; printf '#!/bin/sh\nsleep 6\nprintf "Content-Type: text/plain\\r\\n\\r\\n"\nprintf "%%s" "$VALUE"\n' > /tmp/www/cgi-bin/slow; chmod +x /tmp/www/cgi-bin/slow; exec httpd -f -p 8080 -h /tmp/www`}
			p = p.WithHash()
		}
		p = h.resolve(t, p)
		h.finish(t, h.command("deploy", p, secrets))
		if !releaseVerified {
			p = nativeReleaseJourney(t, h.engine, p, secrets, h.resolve, h.command, h.finish)
			releaseVerified = true
		}
		return p, secrets
	}
}

// Upgrade commands share the host's command stream with its deployments.
func (h *nativeUpgradeHost) next(cmd upgrade.Command) api.ExecutionCommand {
	h.generation++
	raw, _ := stablejson.Marshal(cmd)
	value := jsontext.Value(raw)
	return api.ExecutionCommand{Id: uuid.New(), ServerId: h.server, EnvironmentId: cmd.Plan.Source.EnvironmentID, ResourceId: cmd.Plan.ID, Kind: "upgrade", Action: "inspect", Generation: h.generation, PlanHash: cmd.Digest(), Upgrade: &value, Deadline: time.Now().Add(time.Hour)}
}

// After the journeys, the unrelated unit still serves its routes and data, and later
// work on the host still runs. The scheduler, daemon and volume deletion also read
// finished upgrade records.
func (h *nativeUpgradeHost) undisturbed(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	nativeFilesAndJobs(t, h.engine, h.server)
	second, secondSecrets := h.plan("second", false)
	second = h.resolve(t, second)
	h.finish(t, h.command("deploy", second, secondSecrets))
	h.request(t, "first.example.test", "v1")
	h.request(t, "second.example.test", "v1")
	db, err := pgx.Connect(ctx, h.databaseURL)
	if err != nil {
		t.Fatal("upgrades disturbed an unrelated TCP route")
	}
	defer db.Close(ctx)
	var value string
	if err = db.QueryRow(ctx, "SELECT value FROM fixture").Scan(&value); err != nil || value != "data-survived" {
		t.Fatal("upgrades disturbed an unrelated database", err)
	}
	nativeControllerTransfer(t, h.engine)
	h.refuseInUseVolumeDeletion(t, h.first)
}

// The release a database not yet updated in place runs.
func retiredPostgres17(t *testing.T) domain.PostgresRelease {
	t.Helper()
	var retired domain.PostgresRelease
	for _, r := range domain.PostgresReleases() {
		if r.Major() == 17 && r.Retired() {
			retired = r
		}
	}
	if retired.Image == "" {
		t.Fatal("no retired PostgreSQL 17 release")
	}
	return retired
}

// An upgrade from PostgreSQL 17 to 18, with the agent restarted at each fault point.
// Each runs the current pins.
func interruptedUpgrades(points []string) []upgradeJourney {
	journeys := make([]upgradeJourney, 0, len(points))
	for _, crash := range points {
		journeys = append(journeys, upgradeJourney{strings.TrimPrefix(crash, "upgrade-"), crash, domain.Postgres17Image, domain.PostgresImage})
	}
	return journeys
}

// One upgrade, named for its subtest. A journey with a crash restarts the agent at
// that fault point; one with no target image has a plan made before plans recorded
// their target.
type upgradeJourney struct{ name, crash, source, target string }

// The surrounding native fixture supplies real Docker, ingress and the same
// monotonically increasing command stream used by deployments and backups.
func nativeUpgradeJourney(t *testing.T, e *Engine, journeys []upgradeJourney, newSource func(*testing.T, string) (deployment.Plan, map[string]string), next func(upgrade.Command) api.ExecutionCommand) {
	t.Helper()
	ctx := context.Background()
	e.ResticCLI = "/opt/astilba-platform-tools/restic"
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	e.BackupRoots = append(e.BackupRoots, root)
	for _, j := range journeys {
		crash := j.crash
		t.Run(j.name, func(t *testing.T) {
			p, secrets := newSource(t, j.source)
			a := p.Specification.Applications[1]
			policy := backup.Policy{ID: uuid.New(), Name: "Upgrade recovery", WorkspaceID: uuid.New(), EnvironmentID: p.EnvironmentID, ServerID: p.ServerID, DestinationID: uuid.New(), ResourceID: a.ID, Generation: 1, Method: "postgres-logical", Schedule: backup.Schedule{Timezone: "UTC"}, Retain: 1, Plan: p}
			in := backup.Installation{Policy: policy, Destination: backup.Destination{ID: policy.DestinationID, Name: "Recovery fixture", Kind: "filesystem", Root: root}, Access: backup.Access{Password: "upgrade-repository-password-canary"}}
			plan := upgrade.Plan{ID: uuid.New(), Recipe: 1, PolicyID: policy.ID, ResourceID: a.ID, TargetVolumeID: uuid.New(), TargetPlanID: uuid.New(), TargetRevisionID: uuid.New(), RetainDays: 30, ExpiresAt: time.Now().Add(time.Hour), Source: p, TargetImage: j.target, TargetRoles: domain.PostgresOwner}
			target, err := plan.TargetRelease()
			if err != nil || plan.Validate() != nil {
				t.Fatal("invalid upgrade plan", err)
			}
			source, err := e.sourceContainer(ctx, policy, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if j.name == "complete" {
				state := upgradeState{Command: upgrade.Command{Plan: plan, Installation: in}}
				state.Command.Installation.Access.DatabasePassword = secrets[a.Postgres.PasswordSecretVersionID.String()]
				nativeStoppedPreflight(t, e, state, source.ID, a)
				// The checks run as the preflight runs them: from a helper in the source's namespace.
				checks, stopChecks := context.WithTimeout(ctx, 10*time.Minute)
				defer stopChecks()
				helper, err := e.postgresHelper(checks, "astilba-upgrade-preflight-"+plan.ID.String(), upgradeHelperLabels(state, a, "upgrade-preflight-v1"), source.ID, j.source)
				if err != nil {
					t.Fatal(err)
				}
				defer e.removeHelper(helper)
				t.Run("managed_database_client", func(t *testing.T) {
					// Share the managed application's network identity while holding a real TCP session.
					writer, err := e.Docker.ContainerCreate(ctx, client.ContainerCreateOptions{
						Config: &container.Config{
							Image:  domain.Postgres17Image,
							Cmd:    []string{"psql", "-h", deployment.ServiceName(a.ID), "-U", a.Postgres.Username, "-d", a.Postgres.Database, "-c", "SELECT pg_sleep(60)"},
							Env:    []string{"PGPASSWORD=" + secrets[a.Postgres.PasswordSecretVersionID.String()]},
							Labels: visualLabels(p, uuid.New()),
						},
						HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("container:" + p.ContainerName(p.Specification.Applications[0].ID))},
					})
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						_, _ = e.Docker.ContainerRemove(ctx, writer.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
					}()
					if _, err = e.Docker.ContainerStart(ctx, writer.ID, client.ContainerStartOptions{}); err != nil {
						t.Fatal(err)
					}
					connected := false
					for i := 0; i < 50; i++ {
						raw, err := e.pgQuery(ctx, pgClient{container: source.ID}, a, "SELECT count(*) FROM pg_stat_activity WHERE client_addr IS NOT NULL AND backend_type='client backend'")
						if err == nil && strings.TrimSpace(string(raw)) == "1" {
							connected = true
							break
						}
						time.Sleep(100 * time.Millisecond)
					}
					if !connected {
						t.Fatal("managed application did not establish a database connection")
					}
					if err = e.knownUpgradeWriters(ctx, helper, a, p); err != nil {
						t.Fatalf("managed database client rejected: %v", err)
					}
				})
				for _, condition := range []struct {
					setup, cleanup string
					metadata       bool
				}{
					{"CREATE DATABASE unsupported_database", "DROP DATABASE unsupported_database", false},
					{"ALTER DATABASE app SET search_path=public", "ALTER DATABASE app RESET search_path", false},
					{"REVOKE CONNECT ON DATABASE app FROM PUBLIC", "UPDATE pg_database SET datacl=NULL WHERE datname='app'", false},
					{"COMMENT ON DATABASE postgres IS 'custom maintenance comment'", "COMMENT ON DATABASE postgres IS 'default administrative connection database'", false},
					{"COMMENT ON DATABASE app IS 'custom application comment'", "COMMENT ON DATABASE app IS NULL", false},
					{"CREATE ROLE unsupported_login LOGIN", "DROP ROLE unsupported_login", true},
					{"CREATE EXTENSION pg_trgm", "DROP EXTENSION pg_trgm", true},
					{"UPDATE pg_extension SET extversion='unsupported' WHERE extname='plpgsql'", "UPDATE pg_extension SET extversion='1.0' WHERE extname='plpgsql'", true},
				} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, condition.setup); err != nil {
						t.Fatal(err)
					}
					if condition.metadata {
						err = e.postgresManifest(ctx, helper, a, j.source, &backup.Manifest{})
					} else {
						err = e.upgradeDatabaseChecks(ctx, helper, a, target)
					}
					if err == nil {
						t.Fatalf("unsupported source accepted: %s", condition.setup)
					}
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, condition.cleanup); err != nil {
						t.Fatal(err)
					}
				}
				// A database marked as a template is still one the upgrade would lose.
				for _, statement := range []string{"CREATE DATABASE templated", "ALTER DATABASE templated IS_TEMPLATE true"} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, statement); err != nil {
						t.Fatal(err)
					}
				}
				if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err == nil || !strings.Contains(err.Error(), "additional databases") {
					t.Fatalf("an additional database marked as a template was accepted: %v", err)
				}
				for _, statement := range []string{"ALTER DATABASE templated IS_TEMPLATE false", "DROP DATABASE templated"} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, statement); err != nil {
						t.Fatal(err)
					}
				}

				admin := a
				pg := *a.Postgres
				pg.Database = "postgres"
				admin.Postgres = &pg
				// The restore into a fresh cluster keeps neither database's objects. Before the owner
				// model the database user is a superuser and can add them to either.
				template := a
				templatePG := *a.Postgres
				templatePG.Database = "template1"
				template.Postgres = &templatePG
				for _, database := range []domain.Application{admin, template} {
					for _, object := range []struct{ create, drop string }{
						{"CREATE FUNCTION public.marker() RETURNS integer LANGUAGE sql AS 'SELECT 1'", "DROP FUNCTION public.marker()"},
						{"CREATE TYPE public.marker_state AS ENUM ('ok')", "DROP TYPE public.marker_state"},
						{`CREATE COLLATION public.application_order FROM "C"`, "DROP COLLATION public.application_order"},
						{"SELECT lo_from_bytea(16500000, 'retained data'::bytea)", "SELECT lo_unlink(16500000)"},
						{"CREATE SCHEMA pgcustom; CREATE TABLE pgcustom.records(id integer)", "DROP SCHEMA pgcustom CASCADE"},
						// A dump leaves out PostgreSQL's own schemas, which a superuser can add to too.
						{"CREATE TABLE information_schema.kept(id integer)", "DROP TABLE information_schema.kept"},
						{"CREATE FUNCTION pg_catalog.kept() RETURNS integer LANGUAGE sql AS 'SELECT 1'", "DROP FUNCTION pg_catalog.kept()"},
						// Only temporary tables are left out, not what else a temporary schema holds.
						{"SET allow_system_table_mods = on; CREATE SCHEMA pg_temp_99999; CREATE FUNCTION pg_temp_99999.kept() RETURNS integer LANGUAGE sql AS 'SELECT 1'", "SET allow_system_table_mods = on; DROP SCHEMA pg_temp_99999 CASCADE"},
					} {
						if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, database, object.create); err != nil {
							t.Fatal(err)
						}
						if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err == nil {
							t.Fatalf("%s: maintenance object was accepted", database.Postgres.Database)
						}
						if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, database, object.drop); err != nil {
							t.Fatal(err)
						}
					}
				}
				// Nor does it keep the settings, grants, comment or flags of template1, of template0
				// (PLAT-572), which a superuser can open, change and close again, or of postgres (PLAT-573).
				for _, change := range []struct{ make, undo string }{
					{"ALTER DATABASE template0 ALLOW_CONNECTIONS true; ALTER DATABASE template0 SET work_mem = '8MB'; ALTER DATABASE template0 ALLOW_CONNECTIONS false", "ALTER DATABASE template0 RESET ALL"},
					{"ALTER DATABASE template0 ALLOW_CONNECTIONS true", "ALTER DATABASE template0 ALLOW_CONNECTIONS false"},
					{"GRANT CREATE ON DATABASE template0 TO PUBLIC", "REVOKE CREATE ON DATABASE template0 FROM PUBLIC"},
					{"COMMENT ON DATABASE template0 IS 'kept'", "COMMENT ON DATABASE template0 IS 'unmodifiable empty database'"},
					{"ALTER DATABASE template0 IS_TEMPLATE false", "ALTER DATABASE template0 IS_TEMPLATE true"},
					{`ALTER DATABASE template0 RENAME TO "template0 kept"`, `ALTER DATABASE "template0 kept" RENAME TO template0`},
					{"ALTER DATABASE postgres IS_TEMPLATE true", "ALTER DATABASE postgres IS_TEMPLATE false"},
					{"ALTER DATABASE template1 SET work_mem = '8MB'", "ALTER DATABASE template1 RESET ALL"},
					{"GRANT CREATE ON DATABASE template1 TO PUBLIC", "REVOKE CREATE ON DATABASE template1 FROM PUBLIC"},
					// The default ACL, though initdb takes TEMPORARY from PUBLIC on template1.
					{"GRANT TEMPORARY ON DATABASE template1 TO PUBLIC", "REVOKE TEMPORARY ON DATABASE template1 FROM PUBLIC"},
					{"COMMENT ON DATABASE template1 IS 'kept'", "COMMENT ON DATABASE template1 IS 'default template for new databases'"},
					{"ALTER DATABASE template1 IS_TEMPLATE false", "ALTER DATABASE template1 IS_TEMPLATE true"},
					{"ALTER DATABASE template1 CONNECTION LIMIT 5", "ALTER DATABASE template1 CONNECTION LIMIT -1"},
				} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, admin, change.make); err != nil {
						t.Fatal(err)
					}
					if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err == nil {
						t.Fatalf("a maintenance database changed by %q was accepted", change.make)
					}
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, admin, change.undo); err != nil {
						t.Fatal(err)
					}
				}
				// template0 is always oid 4, so another database named template0 is an additional one.
				for _, statement := range []string{`ALTER DATABASE template0 RENAME TO "template0 kept"`, `CREATE DATABASE template0 TEMPLATE "template0 kept"`} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, statement); err != nil {
						t.Fatal(err)
					}
				}
				if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err == nil || !strings.Contains(err.Error(), "additional databases") {
					t.Fatalf("a database named template0 that isn't template0 was accepted: %v", err)
				}
				for _, statement := range []string{"DROP DATABASE template0", `ALTER DATABASE "template0 kept" RENAME TO template0`} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, statement); err != nil {
						t.Fatal(err)
					}
				}
				nativeUpgradeLocaleRefusals(t, e, helper, source.ID, a, state, target, j.source)
				// Temporary tables go with their sessions, and the temporary schemas the sessions
				// leave behind hold nothing; any role may make them in postgres.
				for _, database := range []domain.Application{admin, template} {
					if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, database, "CREATE TEMPORARY TABLE scratch(id integer)"); err != nil {
						t.Fatal(err)
					}
				}
				// hold runs statement in a session of database that stays open, once ready returns 1
				// in another session, until the returned stop ends it.
				hold := func(database domain.Application, statement, ready string) (stop func()) {
					holding, release := context.WithCancel(ctx)
					held := make(chan struct{})
					go func() {
						defer close(held)
						_, _ = e.pgQuery(holding, pgClient{container: source.ID}, database, statement+"; SELECT pg_sleep(120)")
					}()
					stop = func() {
						_, _ = e.pgQuery(ctx, pgClient{container: source.ID}, database, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND query LIKE "+quoteLiteral(statement+"%"))
						release()
						<-held
					}
					for n := 0; ; n++ {
						out, err := e.pgQuery(ctx, pgClient{container: source.ID}, database, ready)
						if err == nil && strings.TrimSpace(string(out)) == "1" {
							return stop
						}
						if n == 100 {
							stop()
							t.Fatalf("%s: %q never held: %q (%v)", database.Postgres.Database, statement, out, err)
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				stop := hold(admin, "BEGIN; CREATE TEMPORARY TABLE kept(id serial PRIMARY KEY, mood text DEFAULT 'calm' CHECK (id > 0)); CREATE INDEX ON kept(mood); CREATE TEMPORARY VIEW seen AS SELECT * FROM kept; COMMIT", "SELECT count(*) FROM pg_class WHERE relname = 'kept' AND relpersistence = 't'")
				err = e.upgradeDatabaseChecks(ctx, helper, a, target)
				stop()
				if err != nil {
					t.Fatal("template1 and postgres as initdb made them, with temporary tables, were refused:", err)
				}
				// A permanent table using a temporary one's type outlives it, so it counts.
				for _, database := range []domain.Application{admin, template} {
					stop = hold(database, "BEGIN; CREATE TEMPORARY TABLE linked(id integer); CREATE TABLE information_schema.linked(id integer, kept pg_temp.linked); COMMIT", "SELECT count(*) FROM pg_class WHERE oid = 'information_schema.linked'::regclass")
					err = e.upgradeDatabaseChecks(ctx, helper, a, target)
					stop()
					if _, dropErr := e.pgQuery(ctx, pgClient{container: source.ID}, database, "DROP TABLE information_schema.linked"); dropErr != nil {
						t.Fatal(dropErr)
					}
					if err == nil {
						t.Fatalf("%s: a permanent table using a temporary one was accepted", database.Postgres.Database)
					}
				}
				// A session that ends uncleanly, as when the server crashes, leaves its temporary
				// functions and types in its temporary schema. They're refused by name until dropped.
				out, err := e.pgQuery(ctx, pgClient{container: source.ID}, admin, "SELECT min(nspname) FROM pg_namespace WHERE nspname ~ '^pg_temp_[0-9]+$'")
				left := strings.TrimSpace(string(out))
				if err != nil || left == "" {
					t.Fatalf("no temporary schema was left: %q (%v)", out, err)
				}
				// A range type's constructors and multirange go with it, so only the type is named.
				if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, admin, "CREATE FUNCTION "+left+".leftover() RETURNS integer LANGUAGE sql AS 'SELECT 1'; CREATE TYPE "+left+".mood AS ENUM ('calm'); CREATE TYPE "+left+".span AS RANGE (subtype = integer)"); err != nil {
					t.Fatal(err)
				}
				err = e.upgradeDatabaseChecks(ctx, helper, a, target)
				if err == nil || !strings.Contains(err.Error(), "function "+left+".leftover()") || !strings.Contains(err.Error(), "type "+left+".mood") || !strings.Contains(err.Error(), "type "+left+".span") || strings.Contains(err.Error(), "[]") || strings.Contains(err.Error(), "multirange") || strings.Contains(err.Error(), ".span(") {
					t.Fatalf("a crashed session's leftovers weren't named, each once: %v", err)
				}
				if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, admin, "DROP FUNCTION "+left+".leftover(); DROP TYPE "+left+".mood; DROP TYPE "+left+".span"); err != nil {
					t.Fatal(err)
				}
				if err = e.upgradeDatabaseChecks(ctx, helper, a, target); err != nil {
					t.Fatal("the dropped leftovers were still refused:", err)
				}
				// An unknown local client is refused as a client, before the databases are checked: the
				// temporary functions it holds in postgres go with it.
				stop = hold(admin, "BEGIN; CREATE FUNCTION pg_temp.held() RETURNS integer LANGUAGE sql AS 'SELECT 1'; COMMIT", "SELECT count(*) FROM pg_proc WHERE proname = 'held'")
				clients := state
				clients.Command.Plan.ID = uuid.New()
				_, err = e.upgradePreflight(checks, clients, source.ID, a)
				stop()
				if err == nil || !strings.Contains(err.Error(), "disconnect external or unknown database clients") {
					t.Fatalf("an unknown local client holding temporary functions wasn't refused as a client: %v", err)
				}
				// So is one in the application's own database.
				writerContext, stopWriter := context.WithCancel(ctx)
				writerDone := make(chan struct{})
				go func() {
					defer close(writerDone)
					_, _ = e.pgQuery(writerContext, pgClient{container: source.ID}, a, "SELECT pg_sleep(60)")
				}()
				for i := 0; i < 50; i++ {
					raw, _ := e.pgQuery(ctx, pgClient{container: source.ID}, a, "SELECT count(*) FROM pg_stat_activity WHERE pid<>pg_backend_pid() AND backend_type='client backend'")
					if strings.TrimSpace(string(raw)) == "1" {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
				if err = e.knownUpgradeWriters(ctx, helper, a, p); err == nil {
					t.Fatal("unknown local database client accepted")
				}
				if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid<>pg_backend_pid() AND backend_type='client backend'"); err != nil {
					t.Fatal(err)
				}
				stopWriter()
				<-writerDone
				// Prepare makes its own preflight helper under the same name.
				e.removeHelper(helper)
			}
			// As a deployment's database would: only the superuser creates a role, which the user is a
			// member of, and the user gives a table to that role only while the role may create in its schema.
			if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, a, "CREATE ROLE upgrade_reader NOLOGIN; GRANT upgrade_reader TO "+quoteIdentifier(a.Postgres.Username)+"; "+asDatabaseUserSQL(a, `CREATE EXTENSION hstore; CREATE SCHEMA reports; CREATE TABLE reports.events(id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, value hstore NOT NULL UNIQUE); INSERT INTO reports.events(value) VALUES ('a=>b'); GRANT USAGE, CREATE ON SCHEMA reports TO upgrade_reader; ALTER TABLE reports.events OWNER TO upgrade_reader; REVOKE CREATE ON SCHEMA reports FROM upgrade_reader`)); err != nil {
				t.Fatal(err)
			}
			// The context commands are sent with, which the abandoned stop's prepare is cancelled by.
			sendCtx := ctx
			send := func(action string, interrupt bool) Record {
				t.Helper()
				cmd := next(upgrade.Command{Action: action, Plan: plan, Installation: in, Secrets: secrets})
				fired := false
				if interrupt {
					e.Point = func(point string) {
						if point == crash {
							fired = true
							panic("simulated lost acknowledgement")
						}
					}
				}
				func() {
					defer func() {
						if r := recover(); r != nil && !fired {
							panic(r)
						}
					}()
					if err = e.Execute(sendCtx, cmd); err != nil {
						t.Fatal(err)
					}
				}()
				e.Point = nil
				if interrupt && !fired {
					r, err := e.Journal.Record(cmd.Id)
					t.Fatalf("fault point %s was not reached: %s: %s: %v", crash, r.Report.State, r.Report.Note, err)
				}
				if fired {
					// Close/reopen the encrypted journal, as an agent process restart does.
					dir := e.Journal.dir
					if err = e.Journal.Close(); err != nil {
						t.Fatal(err)
					}
					e.Journal, err = Open(dir)
					if err != nil {
						t.Fatal(err)
					}
					if err = e.Execute(ctx, cmd); err != nil {
						t.Fatal(err)
					}
				}
				r, err := e.Journal.Record(cmd.Id)
				if err != nil {
					t.Fatal(err)
				}
				if err = e.Journal.Acknowledge(cmd.Id, r.Report.Sequence); err != nil {
					t.Fatal(err)
				}
				return r
			}
			if j.name == "complete" {
				// refuse prepares a separate plan from the same source, which must be refused for
				// reason before any writer stops.
				refuse := func(reason string) {
					t.Helper()
					refused := plan
					refused.ID = uuid.New()
					cmd := next(upgrade.Command{Action: "prepare", Plan: refused, Installation: in, Secrets: secrets})
					if err := e.Execute(ctx, cmd); err != nil {
						t.Fatal(err)
					}
					if r, err := e.Journal.Record(cmd.Id); err != nil || e.Journal.Acknowledge(cmd.Id, r.Report.Sequence) != nil {
						t.Fatal("the refused upgrade has no record", err)
					}
					state, err := e.Journal.upgrade(refused.ID)
					if err != nil || state.Status.Phase != "rejected" || len(state.Writers) != 0 || !strings.Contains(state.Status.Note, reason) {
						t.Fatalf("an upgrade that must be refused for %q was prepared: %+v: %v", reason, state.Status, err)
					}
					if v, err := e.Docker.ContainerInspect(ctx, source.ID, client.ContainerInspectOptions{}); err != nil || !v.Container.State.Running {
						t.Fatal("the refused upgrade stopped the source database", err)
					}
				}
				// PLAT-549. A deployment that failed after a later release started on the data leaves
				// that release recorded as serving it, so the upgrade from the earlier one is refused.
				recorded, found, err := e.Journal.postgresData(plan.OldVolume())
				if err != nil || !found {
					t.Fatal("the source database's storage has no record", err)
				}
				ahead := postgresData{Image: recorded.Image, Served: domain.Postgres17Image}
				if err = e.Journal.savePostgresData(plan.OldVolume(), ahead); err != nil {
					t.Fatal(err)
				}
				reason := postgresDataRefuses(a, ahead)
				if reason == nil {
					t.Fatal("the later release does not refuse the earlier one")
				}
				refuse(reason.Error())
				if err = e.Journal.savePostgresData(plan.OldVolume(), recorded); err != nil {
					t.Fatal(err)
				}
				// PLAT-546. Before the owner model the database user is a superuser and can add a table
				// to template1, which the restore into a fresh cluster would drop.
				template := a
				pg := *a.Postgres
				pg.Database = "template1"
				template.Postgres = &pg
				if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, template, "CREATE TABLE public.kept(id integer)"); err != nil {
					t.Fatal(err)
				}
				refuse("template1 contains user objects")
				if _, err = e.pgQuery(ctx, pgClient{container: source.ID}, template, "DROP TABLE public.kept"); err != nil {
					t.Fatal(err)
				}
			}
			cutoverCrash := slices.Contains(upgradeCutoverFaults, crash)
			var abandoned abandonedWriterStop
			if crash == abandonedStop {
				abandoned = abandonWriterStop(t, e, p, &sendCtx)
			}
			r := send("prepare", crash != "" && crash != abandonedStop && !cutoverCrash)
			state, err := e.Journal.upgrade(plan.ID)
			if err != nil {
				t.Fatal(err)
			}
			if crash == abandonedStop {
				abandoned.inFlight(t, state)
			}
			if crash != "" && !cutoverCrash {
				if r.Report.State != "failed" || state.Status.Phase != "attention" || state.Status.WritesPossible {
					t.Fatalf("unsafe restart result: %+v", state.Status)
				}
				r = send("return", false)
				if r.Report.State != "succeeded" {
					t.Fatal(r.Report.Note)
				}
				state, _ = e.Journal.upgrade(plan.ID)
				if state.Status.Serving != "old" {
					t.Fatal("old database was not restored")
				}
				if crash == abandonedStop {
					abandoned.running(t, state)
				}
			} else {
				if r.Report.State != "succeeded" || state.Status.Phase != "ready" || state.Status.WritesPossible || !backup.SnapshotID(state.Status.Snapshot) {
					t.Fatalf("prepare: %s %+v", r.Report.Note, state.Status)
				}
				for _, id := range state.Writers {
					v, err := e.Docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
					if err != nil || v.Container.State.Running {
						t.Fatal("writer running before cutover", err)
					}
				}
				r = send("cutover", cutoverCrash)
				if cutoverCrash {
					state, _ = e.Journal.upgrade(plan.ID)
					if r.Report.State != "failed" || !state.Status.WritesPossible {
						t.Fatal("new-write boundary was lost", r.Report.Note)
					}
					if state.Status.Allows("return") {
						t.Fatal("lossy old-volume return was allowed")
					}
					r = send("reconcile", false)
				}
				if r.Report.State != "succeeded" {
					t.Fatal(r.Report.Note)
				}
				state, _ = e.Journal.upgrade(plan.ID)
				if state.Status.Serving != "new" || state.Status.Phase != "complete" {
					t.Fatal("cutover not confirmed")
				}
				policy.Plan = plan.Target()
			}
			current, err := e.sourceContainer(ctx, policy, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			// A deployment runs the plan's digest reference of the pinned release.
			if want := map[bool]string{true: target.Image, false: j.source}[policy.Plan.Hash == plan.Target().Hash]; !deployment.ResolvedImage(want, current.Config.Image) {
				t.Fatalf("the database runs %s, want %s", current.Config.Image, want)
			}
			value, err := e.pgQuery(ctx, pgClient{container: current.ID}, a, "SELECT value::text FROM reports.events")
			if err != nil || !strings.Contains(string(value), `"a"=>"b"`) {
				t.Fatal("records did not survive", err)
			}
			if _, err = e.pgQuery(ctx, pgClient{container: current.ID}, a, "INSERT INTO reports.events(value) VALUES ('c=>d')"); err != nil {
				t.Fatal("application write failed", err)
			}
			if _, err = e.volumePath(ctx, policy, plan.OldVolume()); err != nil {
				t.Fatal("old volume was lost", err)
			}
		})
	}
}

// abandonedWriterStop is a prepare's stop of one of the source's writers, which the prepare stops
// waiting for once Docker has it. Docker carries on with it, and takes its whole timeout: as process
// 1 the writer's httpd doesn't act on the stop signal.
type abandonedWriterStop struct {
	e      *Engine
	direct *client.Client
	// sendCtx is the context commands are sent with, which was send before the prepare.
	sendCtx *context.Context
	send    context.Context
	// web is the writers' application.
	web    string
	writer *atomic.Pointer[string]
	sent   *atomic.Pointer[time.Time]
}

// abandonedStopTimeout is how long Docker takes over the abandoned stop: long enough that the
// return the test sends next starts the writer before it would end.
const abandonedStopTimeout = 30 * time.Second

// abandonWriterStop has e's prepare of p's upgrade, sent with *sendCtx, cancelled once Docker has
// its stop of one of p's web writers.
func abandonWriterStop(t *testing.T, e *Engine, p deployment.Plan, sendCtx *context.Context) abandonedWriterStop {
	t.Helper()
	web := p.Specification.Applications[0].ID.String()
	list, err := e.Docker.ContainerList(context.Background(), client.ContainerListOptions{Filters: make(client.Filters).Add("label", labelResource+"="+web)})
	if err != nil || len(list.Items) == 0 {
		t.Fatal("the source has no web writer", err)
	}
	writers := []string{}
	for _, c := range list.Items {
		writers = append(writers, c.ID)
	}
	a := abandonedWriterStop{e: e, direct: e.Docker, sendCtx: sendCtx, send: *sendCtx, web: web, writer: new(atomic.Pointer[string]), sent: new(atomic.Pointer[time.Time])}
	prepare, cancel := context.WithCancel(*sendCtx)
	t.Cleanup(cancel)
	*sendCtx = prepare
	t.Cleanup(func() { e.Docker, *sendCtx = a.direct, a.send })
	e.Docker = proxiedDockerSocket(t, func(daemon http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			_, rest, _ := strings.Cut(r.URL.Path, "/containers/")
			id, stop := strings.CutSuffix(rest, "/stop")
			if r.Method != http.MethodPost || !stop || !slices.Contains(writers, id) || a.sent.Load() != nil {
				daemon.ServeHTTP(rw, r)
				return
			}
			now := time.Now()
			a.writer.Store(&id)
			a.sent.Store(&now)
			query := r.URL.Query()
			query.Set("t", strconv.Itoa(int(abandonedStopTimeout.Seconds())))
			r.URL.RawQuery = query.Encode()
			trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { cancel() }}
			daemon.ServeHTTP(rw, r.WithContext(httptrace.WithClientTrace(context.WithoutCancel(r.Context()), trace)))
		})
	})
	return a
}

// inFlight checks the prepare stopped waiting for its stop of the writer while Docker was still
// stopping it, and recorded it, and puts back the agent's Docker and the context commands are
// sent with.
func (a abandonedWriterStop) inFlight(t *testing.T, s upgradeState) {
	t.Helper()
	a.e.Docker, *a.sendCtx = a.direct, a.send
	if a.sent.Load() == nil {
		t.Fatalf("the prepare never stopped a web writer: %+v", s.Status)
	}
	writer := *a.writer.Load()
	if !slices.Equal(s.Unsettled, []string{writer}) {
		t.Fatalf("the writer whose stop was under way was recorded as %v unsettled", s.Unsettled)
	}
	if v, err := a.e.Docker.ContainerInspect(context.Background(), writer, client.ContainerInspectOptions{}); err != nil || !v.Container.State.Running {
		t.Fatal("Docker had finished the abandoned stop before the prepare returned", err)
	}
}

// running checks the web writers run once the abandoned stop would have ended, though the return
// that started them found them running before.
func (a abandonedWriterStop) running(t *testing.T, s upgradeState) {
	t.Helper()
	time.Sleep(time.Until(a.sent.Load().Add(abandonedStopTimeout + 5*time.Second)))
	list, err := a.e.Docker.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", labelResource+"="+a.web)})
	if err != nil || len(list.Items) == 0 {
		t.Fatal("the source has no web writer after its return", err)
	}
	for _, c := range list.Items {
		if c.State != "running" {
			t.Fatalf("after the abandoned stop, the web writer %s the return started is %s", containerName(c), c.State)
		}
	}
	if len(s.Unsettled) != 0 {
		t.Fatalf("the return left %v unsettled", s.Unsettled)
	}
}

// PLAT-390. The upgrade preflight inventories the live source's maintenance database with pg_dump
// from a helper in the source's network namespace. Stopped while that dump waits on a lock, it
// leaves nothing running: its helper is removed and the dump's backend ends, though the lock is
// still held.
func nativeStoppedPreflight(t *testing.T, e *Engine, s upgradeState, source string, a domain.Application) {
	t.Helper()
	ctx := context.Background()
	admin := a
	pg := *a.Postgres
	pg.Database = "postgres"
	admin.Postgres = &pg
	db := pgClient{container: source}
	if _, err := e.pgQuery(ctx, db, admin, "CREATE TABLE public.held(id integer); GRANT ALL ON public.held TO "+quoteIdentifier(a.Postgres.Username)); err != nil {
		t.Fatal(err)
	}
	// The lock is held from the managed application's network identity, so the preflight takes its
	// holder for a known writer and goes on to the dump.
	p := s.Command.Plan.Source
	holder, err := e.Docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:  domain.Postgres17Image,
			Cmd:    []string{"psql", "-h", deployment.ServiceName(a.ID), "-U", a.Postgres.Username, "-d", "postgres", "-c", "LOCK TABLE public.held IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(120)"},
			Env:    []string{"PGPASSWORD=" + s.Command.Installation.Access.DatabasePassword},
			Labels: visualLabels(p, uuid.New()),
		},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("container:" + p.ContainerName(p.Specification.Applications[0].ID))},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = e.pgQuery(ctx, db, a, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'LOCK TABLE public.held%'")
		_, _ = e.Docker.ContainerRemove(ctx, holder.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		if _, err := e.pgQuery(ctx, db, admin, "DROP TABLE public.held"); err != nil {
			t.Error(err)
		}
	}()
	if _, err = e.Docker.ContainerStart(ctx, holder.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	until := func(what, sql, want string) {
		t.Helper()
		for n := 0; ; n++ {
			out, err := e.pgQuery(ctx, db, a, sql)
			if err == nil && strings.TrimSpace(string(out)) == want {
				return
			}
			if n == 100 {
				t.Fatalf("%s: %q (%v)", what, out, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	locked := "SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid=l.database WHERE d.datname='postgres' AND l.locktype='relation' AND l.mode='AccessExclusiveLock' AND l.granted"
	until("the lock was never held", locked, "1")
	stopped, stop := context.WithTimeout(ctx, 5*time.Minute)
	defer stop()
	// The polls below are local, so unknown, clients: they start once the preflight has checked
	// its clients, so it doesn't refuse them before its dump.
	clientsChecked := make(chan struct{})
	var once sync.Once
	previous := e.Point
	e.Point = func(point string) {
		if point == "upgrade-preflight-clients-checked" {
			once.Do(func() { close(clientsChecked) })
		}
		if previous != nil {
			previous(point)
		}
	}
	checked := make(chan error, 1)
	go func() {
		_, err := e.upgradePreflight(stopped, s, source, a)
		checked <- err
	}()
	defer func() { e.Point = previous }()
	select {
	case <-clientsChecked:
	case err := <-checked:
		t.Fatal("the preflight ended before its dump:", err)
	}
	until("the preflight's dump never waited on the lock", "SELECT count(*) FROM pg_stat_activity WHERE application_name='pg_dump' AND wait_event_type='Lock' AND client_addr='127.0.0.1'", "1")
	stop()
	if err := <-checked; err == nil {
		t.Fatal("a stopped preflight passed")
	}
	if _, err := e.Docker.ContainerInspect(ctx, "astilba-upgrade-preflight-"+s.Command.Plan.ID.String(), client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatal("the stopped preflight's helper remains:", err)
	}
	until("the stopped preflight's dump remains", "SELECT count(*) FROM pg_stat_activity WHERE application_name='pg_dump'", "0")
	until("the lock was released early", locked, "1")
}
