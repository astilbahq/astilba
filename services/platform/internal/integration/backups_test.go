package integration

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
)

func TestBackupScopeHydrationReportsAndCutover(t *testing.T) {
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	prefix := "/api/v1/workspaces/" + ws.String()
	var project api.Project
	b.call("POST", prefix+"/projects", map[string]string{"name": "Recovery"}, 201, &project)
	var env api.Environment
	b.call("POST", prefix+"/projects/"+project.Id.String()+"/environments", map[string]string{"name": "Database"}, 201, &env)
	path := prefix + "/projects/" + project.Id.String() + "/environments/" + env.Id.String()
	var secret api.SecretVersion
	b.call("POST", path+"/secrets", map[string]string{"name": "Database password", "value": "database-password-canary"}, 201, &secret)
	pg, vol := uuid.New(), uuid.New()
	image := domain.PostgresImage
	spec := domain.Specification{Version: 1, Variables: []domain.Variable{}, Applications: []domain.Application{{ID: pg, Name: "Database", Kind: "postgres", Source: domain.ApplicationSource{Kind: "image", Image: &image}, Postgres: &domain.Postgres{Username: "app", Database: "app", PasswordSecretVersionID: secret.Id, Roles: domain.PostgresOwner}, Mounts: []domain.VolumeMount{{VolumeID: vol, Target: "/var/lib/postgresql"}}}}, Volumes: []domain.Volume{{ID: vol, Name: "Data"}}}
	var draft api.Revision
	b.call("PUT", path+"/draft", map[string]any{"baseRevisionId": env.DraftRevisionId, "specification": spec}, 200, &draft)
	enrolled, in, token := enrollment(t, f, b, ws, "deployment")
	yes := true
	in.Capabilities.Visual = &yes
	in.Capabilities.Backups = &yes
	agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
	poll := func(id uuid.UUID) api.ExecutionCommand {
		t.Helper()
		var p api.AgentPoll
		agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/poll", token, nil, 200, &p)
		if p.Command == nil || p.Command.Id != id {
			t.Fatal("command not dispatched")
		}
		return *p.Command
	}
	report := func(c api.ExecutionCommand, obs *deployment.Observation) {
		t.Helper()
		r := api.AgentReport{Id: c.Id, Generation: c.Generation, PlanHash: c.PlanHash, Sequence: 1, State: "succeeded", Steps: []api.ExecutionStep{}}
		if obs != nil {
			raw, _ := stablejson.Marshal(obs)
			r.Observation = (*jsontext.Value)(&raw)
		}
		agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/report", token, r, 204, nil)
	}
	var plan deployment.Status
	b.call("POST", path+"/deployment-plans", api.VisualPlanRequest{ServerId: enrolled.Server.Id, BaseRevisionId: draft.Id}, 201, &plan)
	report(poll(plan.OperationID), &deployment.Observation{ObservedAt: time.Now(), Resources: []deployment.Resource{}, Images: map[string]string{pg.String(): image}, StateHash: strings.Repeat("a", 64)})
	b.call("GET", path+"/deployment-plans/"+plan.ID.String(), nil, 200, &plan)
	var op api.Operation
	b.call("POST", path+"/deployment-plans/"+plan.ID.String()+"/apply", api.ApplyVisualPlan{IdempotencyKey: uuid.New(), ApproveHostChanges: approved()}, 201, &op)
	report(poll(op.Id), &deployment.Observation{ObservedAt: time.Now(), Applied: true, Resources: []deployment.Resource{{ID: pg, Kind: "service", State: "healthy", Image: image}}, StateHash: strings.Repeat("b", 64)})
	var dest backup.Destination
	b.call("POST", prefix+"/backup-destinations", map[string]any{"name": "Recovery bucket", "kind": "s3", "serverId": enrolled.Server.Id, "root": "", "endpoint": "https://storage.example.test", "bucket": "recovery-fixture", "region": "test-1", "access": map[string]string{"accessKey": "storage-key-canary", "secretKey": "storage-secret-canary", "password": ""}}, 201, &dest)
	password := "repository-password-canary"
	input := api.BackupPolicyRequest{Name: "Daily backup", ResourceId: pg, DestinationId: dest.ID, Method: "postgres-logical", Schedule: api.DailySchedule{Hour: 2, Minute: 30, Timezone: "Europe/London"}, Retain: 7, Enabled: true, Command: []string{}, Password: &password}
	var policy backup.Policy
	b.call("POST", path+"/backup-policies", input, 201, &policy)
	for _, route := range []string{prefix + "/backup-destinations", path + "/backup-policies"} {
		raw := b.call("GET", route, nil, 200, nil)
		if strings.Contains(string(raw), "canary") {
			t.Fatal("public response exposed credentials")
		}
	}
	commandInput := api.BackupCommandRequest{Action: "install", RequestKey: uuid.New(), Snapshot: ""}
	commandPath := path + "/backup-policies/" + policy.ID.String() + "/commands"
	b.call("POST", commandPath, commandInput, 202, &op)
	var again api.Operation
	b.call("POST", commandPath, commandInput, 202, &again)
	if op.Id != again.Id {
		t.Fatal("command replay duplicated operation")
	}
	c := poll(op.Id)
	if c.Backup == nil || !strings.Contains(string(*c.Backup), password) || !strings.Contains(string(*c.Backup), "storage-secret-canary") {
		t.Fatal("assigned backup agent did not receive repository credentials")
	}
	var persisted []byte
	if err := f.st.Pool.QueryRow(context.Background(), "SELECT command FROM execution_operations WHERE id=$1", op.Id).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(persisted), "canary") {
		t.Fatal("plaintext access persisted in execution command")
	}
	report(c, nil)
	b.call("POST", commandPath, api.BackupCommandRequest{Action: "backup", RequestKey: uuid.New(), Snapshot: ""}, 202, &op)
	uploadedCommand := poll(op.Id)
	var upload backup.Command
	if uploadedCommand.Backup == nil || json.Unmarshal(*uploadedCommand.Backup, &upload) != nil || upload.TargetID != uuid.Nil {
		t.Fatal("an upload was assigned an uncreated restore target")
	}
	report(uploadedCommand, nil)
	advanced := input
	kind, expression, timeout := api.Cron, "*/15 * * * *", 60
	advanced.Name = "Cron backup"
	advanced.Schedule = api.DailySchedule{Kind: &kind, Expression: &expression, Timezone: "UTC"}
	advanced.TimeoutSeconds = &timeout
	b.call("POST", path+"/backup-policies", advanced, 400, nil)
	heartbeat := func() {
		agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/heartbeat", token, api.AgentHeartbeat{Capabilities: in.Capabilities, Preflight: in.Preflight}, 200, nil)
	}
	in.Capabilities.Schedules = &yes
	heartbeat()
	var cronPolicy backup.Policy
	b.call("POST", path+"/backup-policies", advanced, 201, &cronPolicy)
	if cronPolicy.Schedule.Expression != expression || cronPolicy.TimeoutSeconds != 60 {
		t.Fatal("general schedule configuration lost")
	}
	cronPath := path + "/backup-policies/" + cronPolicy.ID.String() + "/commands"
	b.call("POST", cronPath, api.BackupCommandRequest{Action: "install", RequestKey: uuid.New()}, 202, &op)
	in.Capabilities.Schedules = nil
	heartbeat()
	agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/poll", token, nil, 400, nil)
	in.Capabilities.Schedules = &yes
	heartbeat()
	general := poll(op.Id)
	if general.Kind != "schedule" || general.Backup == nil || !strings.Contains(string(*general.Backup), password) {
		t.Fatal("general command lost capability fence/hydration")
	}
	report(general, nil)
	in.Capabilities.Schedules = nil
	heartbeat()
	b.call("POST", cronPath, api.BackupCommandRequest{Action: "backup", RequestKey: uuid.New()}, 400, nil)
	status := backup.Status{PolicyID: policy.ID, Generation: 1, Next: time.Now().Add(time.Hour), Runs: []backup.Run{}}
	now := time.Now()
	target := uuid.New()
	// A backup an earlier 18 release took, restored by the database's own, later release.
	var retired18 string
	// The oldest, an earlier version rather than an earlier build of the current one.
	for _, r := range domain.PostgresReleases() {
		if r.Major() == 18 && r.Retired() && retired18 == "" {
			retired18 = r.Image
		}
	}
	manifest := backup.Manifest{Roles: []backup.Role{}, Extensions: []string{}, Recipe: 1, PolicyID: policy.ID, EnvironmentID: env.Id, ResourceID: pg, Method: "postgres-logical", Image: retired18}
	run := backup.Run{ID: uuid.New(), PolicyID: policy.ID, Generation: 1, ScheduledAt: now, StartedAt: now, FinishedAt: &now, State: "succeeded", Snapshot: strings.Repeat("a", 64), Verified: false, TargetID: target, RestoreImage: image, RestoreRoles: domain.PostgresOwner, Manifest: &manifest, ManifestHash: backup.Hash(manifest)}
	// A verified restore an agent from before the release rule made of an archive another
	// PostgreSQL major wrote: its target was initialised with that major, which the deployed
	// database cannot open.
	major17 := manifest
	major17.Image = domain.Postgres17Image
	crossMajor := run
	crossMajor.ID, crossMajor.TargetID, crossMajor.Verified, crossMajor.RestoreImage, crossMajor.Manifest, crossMajor.ManifestHash = uuid.New(), uuid.New(), true, "", &major17, backup.Hash(major17)
	status.Runs = append(status.Runs, run, crossMajor)
	send := func(seq int64, want int) {
		raw, _ := stablejson.Marshal(status)
		agentRequest(t, f.server.Client(), f.server.URL, "/agent/v1/schedule-reports", token, map[string]any{"sequence": seq, "status": jsontext.Value(raw)}, want, nil)
	}
	send(1, 204)
	send(1, 204)
	var got backup.Status
	b.call("GET", path+"/backup-policies/"+policy.ID.String()+"/status", nil, 200, &got)
	if len(got.Runs) != 2 {
		t.Fatal("report retry duplicated a scheduled run")
	}
	cutover := path + "/backup-policies/" + policy.ID.String() + "/cutover"
	b.call("POST", cutover, api.BackupCutoverRequest{BaseRevisionId: draft.Id, RunId: run.ID}, 409, nil)
	if raw := b.call("POST", cutover, api.BackupCutoverRequest{BaseRevisionId: draft.Id, RunId: crossMajor.ID}, 400, nil); !strings.Contains(string(raw), "restore.compatibility") {
		t.Fatalf("a cutover across PostgreSQL majors was not refused as incompatible: %s", raw)
	}
	status.Runs[0].Verified = true
	uploadRecord := status.Runs[0]
	uploadRecord.ID = upload.RunID
	uploadRecord.TargetID = uuid.Nil
	status.Runs = append(status.Runs, uploadRecord)
	// A PostgreSQL 17 backup of this PostgreSQL 18 database, as one from before the upgrade.
	older := uploadRecord
	older.ID, older.TargetID, older.Snapshot, older.RestoreImage = uuid.New(), uuid.New(), strings.Repeat("c", 64), domain.Postgres17Image
	olderManifest := *older.Manifest
	olderManifest.Image = domain.Postgres17Image
	older.Manifest = &olderManifest
	status.Runs = append(status.Runs, older)
	reported := status.Runs[0]
	status.Runs[0].RestoreImage = "postgres:18.7-alpine3.23"
	send(2, 400)
	status.Runs[0] = reported
	send(2, 204)
	b.call("POST", cutover, api.BackupCutoverRequest{BaseRevisionId: draft.Id, RunId: upload.RunID}, 409, nil)
	refused := string(b.call("POST", commandPath, api.BackupCommandRequest{Action: "restore", RequestKey: uuid.New(), Snapshot: older.Snapshot}, 400, nil))
	if !strings.Contains(refused, "Restore refused: this backup was taken on PostgreSQL 17") || !strings.Contains(refused, "restore it into a PostgreSQL 17 database instead") {
		t.Fatalf("a restore across majors was not refused with its reason: %s", refused)
	}
	refused = string(b.call("POST", cutover, api.BackupCutoverRequest{BaseRevisionId: draft.Id, RunId: older.ID}, 400, nil))
	if !strings.Contains(refused, "restore.compatibility") || !strings.Contains(refused, "cannot open data PostgreSQL 17") {
		t.Fatalf("data another major wrote was offered for cutover: %s", refused)
	}
	var next api.Revision
	b.call("POST", cutover, api.BackupCutoverRequest{BaseRevisionId: draft.Id, RunId: run.ID}, 200, &next)
	var restored domain.Specification
	if json.Unmarshal(next.Specification, &restored) != nil || restored.Applications[0].Mounts[0].VolumeID != target {
		t.Fatal("cutover draft did not bind the fresh target")
	}
	// The target records the major its restore initialised it with before any plan mounts it.
	var major *string
	if err := f.st.Pool.QueryRow(context.Background(), "SELECT postgres_major FROM managed_volumes WHERE environment_id=$1 AND id=$2 AND NOT deleted", env.Id, target).Scan(&major); err != nil || major == nil || *major != domain.PostgresMajor(image) {
		t.Fatal("the restore target's PostgreSQL major was not recorded", err)
	}
	var applied *uuid.UUID
	if err := f.st.Pool.QueryRow(context.Background(), "SELECT applied_revision_id FROM environments WHERE id=$1", env.Id).Scan(&applied); err != nil || applied == nil || *applied != draft.Id {
		t.Fatal("preparing cutover applied it without review")
	}
	wrong := prefix + "/projects/" + uuid.NewString() + "/environments/" + env.Id.String() + "/backup-policies"
	b.call("GET", wrong, nil, 404, nil)
	foreign := policy.ID
	status.PolicyID = uuid.New()
	send(3, 404)
	status.PolicyID = foreign
	if err := f.st.Rewrap(context.Background(), "test", ""); err != nil {
		t.Fatal(err)
	}
	b.call("POST", prefix+"/invitations", map[string]string{"email": "backup-viewer@example.test", "role": "viewer"}, 201, nil)
	invite := tokenFromLinkMail(t, f, "/invitation")
	viewer := f.browser(t)
	var session api.Session
	viewer.call("POST", "/api/v1/auth/invitations/accept", map[string]string{"token": invite, "name": "Viewer", "password": f.password}, 200, &session)
	viewer.csrf = session.CsrfToken
	viewer.call("POST", commandPath, api.BackupCommandRequest{Action: "backup", RequestKey: uuid.New(), Snapshot: ""}, 403, nil)
}

// Backup destinations and policies hold storage credentials, and a policy's commands hand them to
// its server, so each needs recent authentication. A stale session is refused before anything is
// stored, sealed, queued or audited, and before management is given any keys; once the owner
// confirms their identity, the same requests succeed.
func TestBackupCredentialsNeedRecentAuthentication(t *testing.T) {
	f := setup(t)
	b := f.browser(t)
	ws := b.login("owner@example.test", f.password).Workspaces[0].Id
	p := newReportingPolicy(t, f, b, ws, "Stale")
	prefix := "/api/v1/workspaces/" + ws.String()
	environment := strings.TrimSuffix(p.path, "/backup-policies/"+p.policy.ID.String())
	password := "repository-password-fixture"
	created := api.BackupPolicyRequest{Name: "Second backup", ResourceId: p.policy.ResourceID, DestinationId: p.policy.DestinationID, Method: "postgres-logical", Schedule: api.DailySchedule{Hour: 3, Minute: 0, Timezone: "UTC"}, Retain: 7, Enabled: true, Command: []string{}, Password: &password}
	updated := created
	updated.Name, updated.Retain, updated.BaseGeneration = p.policy.Name, 3, p.policy.Generation
	requests := []struct {
		method, path string
		body         any
		status       int
	}{
		{"POST", prefix + "/backup-destinations", map[string]any{"name": "Second bucket", "kind": "s3", "serverId": p.server, "root": "", "endpoint": "https://storage.example.test", "bucket": "stale-fixture", "region": "test-1", "access": map[string]string{"accessKey": "storage-key", "secretKey": "storage-secret", "password": ""}}, 201},
		{"POST", environment + "/backup-policies", created, 201},
		{"PUT", p.path, updated, 200},
		{"POST", p.path + "/commands", api.BackupCommandRequest{Action: "install", RequestKey: uuid.New()}, 202},
	}
	ctx := context.Background()
	effects := func() (n [3]int) {
		t.Helper()
		for i, query := range []string{
			"SELECT count(*) FROM execution_operations WHERE workspace_id=$1",
			"SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action LIKE 'backup.%'",
			"SELECT count(*) FROM secret_access WHERE workspace_id=$1",
		} {
			if err := f.st.Pool.QueryRow(ctx, query, ws).Scan(&n[i]); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}
	before := effects()

	f.auth.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }
	for _, r := range requests {
		status, body := b.request(r.method, r.path, r.body)
		var problem struct {
			Code string `json:"code"`
		}
		if status != http.StatusForbidden || json.Unmarshal(body, &problem) != nil || problem.Code != domain.RecentRequired.Code {
			t.Fatalf("a stale session's %s %s = %d %s, want %s", r.method, r.path, status, body, domain.RecentRequired.Code)
		}
	}
	if after := effects(); after != before {
		t.Fatalf("refused requests left operations, audit records or key access %v, before %v", after, before)
	}
	var destinations []backup.Destination
	b.call("GET", prefix+"/backup-destinations", nil, 200, &destinations)
	var policies []backup.Policy
	b.call("GET", environment+"/backup-policies", nil, 200, &policies)
	if len(destinations) != 1 || len(policies) != 1 || policies[0].Generation != p.policy.Generation || policies[0].Retain != p.policy.Retain {
		t.Fatalf("refused requests changed the workspace's backups: %+v %+v", destinations, policies)
	}

	b.reauthenticate(map[string]string{"password": f.password}, 200)
	for _, r := range requests {
		b.call(r.method, r.path, r.body, r.status, nil)
	}
}
