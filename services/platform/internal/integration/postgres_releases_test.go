package integration

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/google/uuid"
)

// The dashboard reads the PostgreSQL releases from the server. A retired release stays valid for a
// database that runs it, but a draft cannot start a new database on one.
func TestPostgresReleasesAndRetiredReleaseDrafts(t *testing.T) {
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	prefix := "/api/v1/workspaces/" + ws.String()
	var releases []api.PostgresRelease
	b.call("GET", prefix+"/postgres-releases", nil, 200, &releases)
	b.call("GET", "/api/v1/workspaces/"+uuid.NewString()+"/postgres-releases", nil, 404, nil)
	if len(releases) != len(domain.PostgresReleases()) {
		t.Fatalf("listed %d releases", len(releases))
	}
	var retired api.PostgresRelease
	current := map[int]string{}
	for _, r := range releases {
		known, ok := domain.PostgresReleaseOf(r.Image)
		if !ok || r.Name != known.Name() || r.Major != known.Major() || r.Mount != known.Mount || r.Current == known.Retired() {
			t.Fatalf("release %+v differs from the server's", r)
		}
		if r.Current {
			current[r.Major] = r.Image
		} else if r.Major == 18 {
			retired = r
		}
	}
	if current[18] != domain.PostgresImage || current[17] != domain.Postgres17Image || retired.Image == "" {
		t.Fatalf("current releases %v, retired %+v", current, retired)
	}
	var project api.Project
	b.call("POST", prefix+"/projects", map[string]string{"name": "Releases"}, 201, &project)
	var env api.Environment
	b.call("POST", prefix+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Database"}, 201, &env)
	path := prefix + "/projects/" + project.Id.String() + "/environments/" + env.Id.String()
	var secret api.SecretVersion
	b.call("POST", path+"/secrets", map[string]string{"name": "Database password", "value": "releases-password-canary"}, 201, &secret)
	spec := func(image, mount string) domain.Specification {
		pg, vol := uuid.New(), uuid.New()
		return domain.Specification{Version: 1, Variables: []domain.Variable{}, Applications: []domain.Application{{ID: pg, Name: "Database", Kind: "postgres", Source: domain.ApplicationSource{Kind: "image", Image: &image}, Postgres: &domain.Postgres{Username: "app", Database: "app", PasswordSecretVersionID: secret.Id, Roles: domain.PostgresOwner}, Mounts: []domain.VolumeMount{{VolumeID: vol, Target: mount}}}}, Volumes: []domain.Volume{{ID: vol, Name: "Data"}}}
	}
	refused := string(b.call("PUT", path+"/draft", map[string]any{"baseRevisionId": env.DraftRevisionId, "specification": spec(retired.Image, retired.Mount)}, 400, nil))
	if !strings.Contains(refused, "applications.postgres.retired") || !strings.Contains(refused, "is retired, so Database cannot start on it") {
		t.Fatalf("a new database started on a retired release: %s", refused)
	}
	var draft api.Revision
	b.call("PUT", path+"/draft", map[string]any{"baseRevisionId": env.DraftRevisionId, "specification": spec(domain.PostgresImage, domain.PostgresMount(domain.PostgresImage))}, 200, &draft)
	// An agent from before the release list would refuse the plan as invalid; management says why.
	enrolled, in, token := enrollment(t, f, b, ws, "deployment")
	yes := true
	in.Capabilities.Visual, in.Capabilities.PostgresReleases, in.Capabilities.PostgresOwnerRole = &yes, nil, nil
	agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
	request := api.VisualPlanRequest{ServerId: enrolled.Server.Id, BaseRevisionId: draft.Id}
	refused = string(b.call("POST", path+"/deployment-plans", request, 400, nil))
	if !strings.Contains(refused, "before running PostgreSQL "+retiredSuccessor(releases)+" there: its agent does not know that release") {
		t.Fatalf("an agent that does not know the release was sent it: %s", refused)
	}
	in.Capabilities.PostgresReleases = agentPostgresReleases()
	agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/heartbeat", token, api.AgentHeartbeat{Capabilities: in.Capabilities, Preflight: in.Preflight}, 200, nil)
	// PLAT-450. An agent from before the owner model would make the database user the cluster's
	// superuser.
	refused = string(b.call("POST", path+"/deployment-plans", request, 400, nil))
	if !strings.Contains(refused, "server.capabilities.postgresOwnerRole") || !strings.Contains(refused, "its agent would make the database user PostgreSQL's superuser") {
		t.Fatalf("an agent from before the owner model was sent a database: %s", refused)
	}
	in.Capabilities.PostgresOwnerRole = agentPostgresOwnerRole()
	agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/heartbeat", token, api.AgentHeartbeat{Capabilities: in.Capabilities, Preflight: in.Preflight}, 200, nil)
	b.call("POST", path+"/deployment-plans", request, 201, nil)
	// A new database's user is never the superuser, so a plan for one from before is refused.
	legacy := spec(domain.PostgresImage, domain.PostgresMount(domain.PostgresImage))
	legacy.Applications[0].Postgres.Roles = ""
	var legacyDraft api.Revision
	b.call("PUT", path+"/draft", map[string]any{"baseRevisionId": draft.Id, "specification": legacy}, 200, &legacyDraft)
	refused = string(b.call("POST", path+"/deployment-plans", api.VisualPlanRequest{ServerId: enrolled.Server.Id, BaseRevisionId: legacyDraft.Id}, 400, nil))
	if !strings.Contains(refused, "applications.postgres.roles") || !strings.Contains(refused, "must use the owner role model") || !strings.Contains(refused, `add \"roles\": \"owner\" to Database's postgres settings`) {
		t.Fatalf("a new database whose user is the superuser was planned: %s", refused)
	}
}

// agentPostgresOwnerRole is what a current agent advertises: it runs managed databases in the
// owner model.
func agentPostgresOwnerRole() *bool {
	yes := true
	return &yes
}

func retiredSuccessor(releases []api.PostgresRelease) string {
	for _, r := range releases {
		if r.Current && r.Major == 18 {
			return r.Name
		}
	}
	return ""
}

// agentPostgresReleases is what a current agent advertises: every release it knows.
func agentPostgresReleases() *[]string {
	out := []string{}
	for _, r := range domain.PostgresReleases() {
		out = append(out, r.Image)
	}
	return &out
}

// refuseOlderMember shows a cross-host plan refused, naming the member, when a member's agent does
// not know the database's release: every member validates the whole specification. The member's
// background heartbeat drops the list while flag holds its number.
func refuseOlderMember(t *testing.T, f *fixture, b *browser, flag *atomic.Int32, member execution.Identity, in api.AgentEnrollment, name, path string, draft, primary uuid.UUID, ready func()) {
	t.Helper()
	flag.Store(2)
	older := in.Capabilities
	older.PostgresReleases = nil
	if _, err := f.execution.Heartbeat(context.Background(), member, api.AgentHeartbeat{Capabilities: older, Preflight: in.Preflight}); err != nil {
		t.Fatal(err)
	}
	ready()
	if refused := string(b.call("POST", path+"/deployment-plans", api.VisualPlanRequest{BaseRevisionId: draft, ServerId: primary}, 400, nil)); !strings.Contains(refused, "Update the agent on "+name+" before running PostgreSQL") {
		t.Fatalf("a member that does not know the release was planned onto: %s", refused)
	}
	flag.Store(0)
	if _, err := f.execution.Heartbeat(context.Background(), member, api.AgentHeartbeat{Capabilities: in.Capabilities, Preflight: in.Preflight}); err != nil {
		t.Fatal(err)
	}
}

// PLAT-664. A pin bump retires releases that stored drafts and plans already name, so the rule that
// no database starts on a retired release holds where a plan is prepared and applied, not only where
// a draft is saved. A database the environment already runs on the release may stay there.
func TestPlanRefusesANewDatabaseOnAReleaseRetiredSinceItsDraft(t *testing.T) {
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	prefix := "/api/v1/workspaces/" + ws.String()
	var project api.Project
	b.call("POST", prefix+"/projects", map[string]string{"name": "Pin bump"}, 201, &project)
	// Both kinds of retired release: an earlier version, and an earlier build of the current one.
	var retired []domain.PostgresRelease
	current, _ := domain.CurrentPostgres(18)
	for _, r := range domain.PostgresReleases() {
		if r.Major() == 18 && r.Retired() {
			retired = append(retired, r)
		}
	}
	if !slices.ContainsFunc(retired, func(r domain.PostgresRelease) bool { return r.Version == current.Version }) || !slices.ContainsFunc(retired, func(r domain.PostgresRelease) bool { return r.Version < current.Version }) {
		t.Fatalf("PostgreSQL 18 has no earlier version and earlier build to retire: %+v", retired)
	}
	for _, release := range retired {
		// A server runs one operation at a time, so each case plans onto its own.
		enrolled, in, _ := enrollment(t, f, b, ws, "deployment")
		yes := true
		in.Capabilities.Visual = &yes
		agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
		server := enrolled.Server.Id
		var env api.Environment
		b.call("POST", prefix+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Database " + release.Name()}, 201, &env)
		path := prefix + "/projects/" + project.Id.String() + "/environments/" + env.Id.String()
		var secret api.SecretVersion
		b.call("POST", path+"/secrets", map[string]string{"name": "Database password", "value": "pin-bump-password-canary"}, 201, &secret)
		image, pg, vol := release.Image, uuid.New(), uuid.New()
		spec := domain.Specification{Version: 1, Variables: []domain.Variable{}, Applications: []domain.Application{{ID: pg, Name: "Database", Kind: "postgres", Source: domain.ApplicationSource{Kind: "image", Image: &image}, Postgres: &domain.Postgres{Username: "app", Database: "app", PasswordSecretVersionID: secret.Id, Roles: domain.PostgresOwner}, Mounts: []domain.VolumeMount{{VolumeID: vol, Target: release.Mount}}}}, Volumes: []domain.Volume{{ID: vol, Name: "Data"}}}
		// The draft was saved while its release was current; saving it now is refused.
		if refused := string(b.call("PUT", path+"/draft", map[string]any{"baseRevisionId": env.DraftRevisionId, "specification": spec}, 400, nil)); !strings.Contains(refused, domain.RetiredPostgresField) {
			t.Fatalf("a draft starting a database on the retired %s was refused otherwise: %s", release.Name(), refused)
		}
		draft := uuid.New()
		if _, err := f.st.Pool.Exec(t.Context(), "INSERT INTO specification_revisions(workspace_id,environment_id,id,author_id,specification,content_hash) VALUES($1,$2,$3,$4,$5,$6)", ws, env.Id, draft, f.owner, claimBytes(t, spec), make([]byte, 32)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.Pool.Exec(t.Context(), "UPDATE environments SET draft_revision_id=$1 WHERE id=$2", draft, env.Id); err != nil {
			t.Fatal(err)
		}
		want := "PostgreSQL " + release.Name() + " is retired, so Database cannot start on it. Choose PostgreSQL " + current.Name() + " for it."
		refused := string(b.call("POST", path+"/deployment-plans", api.VisualPlanRequest{ServerId: server, BaseRevisionId: draft}, 400, nil))
		if !strings.Contains(refused, domain.RetiredPostgresField) || !strings.Contains(refused, want) {
			t.Fatalf("a new database was planned on the retired %s: %s", release.Name(), refused)
		}
		// A plan prepared before the pin bump is refused when applied.
		planned := storeResolvedPlan(t, f, ws, env.Id, server, draft)
		refused = string(b.call("POST", path+"/deployment-plans/"+planned.String()+"/apply", api.ApplyVisualPlan{IdempotencyKey: uuid.New()}, 400, nil))
		if !strings.Contains(refused, domain.RetiredPostgresField) || !strings.Contains(refused, want) {
			t.Fatalf("a plan of a new database on the retired %s was applied: %s", release.Name(), refused)
		}
		// Once the environment runs the database on the release, it may be redeployed there.
		recordReviewedDeployment(t, f, ws, env.Id, draft, server, nil)
		b.call("POST", path+"/deployment-plans", api.VisualPlanRequest{ServerId: server, BaseRevisionId: draft}, 201, nil)
	}
}

// storeResolvedPlan stores the plan an agent resolved for revision, ready to apply, as one prepared
// before the release table changed would be.
func storeResolvedPlan(t *testing.T, f *fixture, ws, env, server, revision uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	var unit uuid.UUID
	var raw []byte
	if err := f.st.Pool.QueryRow(ctx, "SELECT u.id,r.specification FROM deployment_units u JOIN specification_revisions r ON r.workspace_id=u.workspace_id AND r.environment_id=u.environment_id WHERE u.workspace_id=$1 AND u.environment_id=$2 AND u.primary_unit AND r.id=$3", ws, env, revision).Scan(&unit, &raw); err != nil {
		t.Fatal(err)
	}
	spec, _, err := domain.ParseSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]string{}
	for _, app := range spec.Applications {
		images[app.ID.String()] = *app.Source.Image
	}
	var generation int64
	if err := f.st.Pool.QueryRow(ctx, "UPDATE environments SET execution_generation=execution_generation+1 WHERE workspace_id=$1 AND id=$2 RETURNING execution_generation", ws, env).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	plan := deployment.Plan{ID: uuid.New(), ServerID: server, EnvironmentID: env, UnitID: unit, RevisionID: revision, Recipe: deployment.Recipe, ExpiresAt: time.Now().Add(time.Hour), Specification: spec, Images: images}.WithHash()
	body := deployment.Payload{Action: "resolve", Plan: plan}
	resolve := api.ExecutionCommand{Id: uuid.New(), ServerId: server, EnvironmentId: env, ResourceId: unit, Generation: generation, Kind: "visual", Action: "inspect", PlanHash: body.Digest(), Deadline: time.Now().Add(time.Hour), Visual: claimMessage(t, body)}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO execution_operations(id,workspace_id,server_id,environment_id,generation,request_key,command,kind,state,report_sequence) VALUES($1,$2,$3,$4,$5,$6,$7,'visual','succeeded',1)", []any{resolve.Id, ws, server, env, generation, uuid.New(), claimBytes(t, resolve)}},
		{"INSERT INTO visual_requests(id,workspace_id,server_id,environment_id,unit_id,revision_id,operation_id,candidate) VALUES($1,$2,$3,$4,$5,$6,$7,'{}')", []any{plan.ID, ws, server, env, unit, revision, resolve.Id}},
		{"INSERT INTO visual_plans(id,workspace_id,environment_id,plan,host_review) VALUES($1,$2,$3,$4,false)", []any{plan.ID, ws, env, claimBytes(t, plan)}},
	} {
		if _, err := f.st.Pool.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	return plan.ID
}
