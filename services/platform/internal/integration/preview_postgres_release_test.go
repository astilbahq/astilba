package integration

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/google/uuid"
)

// PLAT-664. A pin bump can retire the release a preview's database was created on before the
// preview first deploys. Nobody edits a preview's draft, so promotion moves the database to the
// current release instead of every plan refusing the preview, and a plan made before the bump that
// is refused when applied is made again.
func TestPreviewDatabaseMovesOffAReleaseRetiredBeforeItDeploys(t *testing.T) {
	h := newHungPreview(t)
	preview, env, current, retired := previewCreatedOnARetiredRelease(t, h)
	reportPreviewBuild(t, h)
	h.waitPreview(t, "deploying")
	_, raw := previewDraft(t, h, env)
	if got := previewDatabaseImage(t, raw); got != current.Image {
		t.Fatalf("the preview's database was promoted on %s, not the current release", got)
	}
	// A plan prepared before the bump resolves to the earlier build and is refused when applied, so
	// the preview prepares another.
	var plan uuid.UUID
	var operation uuid.UUID
	var candidate []byte
	if err := h.f.st.Pool.QueryRow(t.Context(), "SELECT r.id,r.operation_id,r.candidate FROM preview_requests p JOIN visual_requests r ON r.id=p.plan_id WHERE p.id=$1", preview.Id).Scan(&plan, &operation, &candidate); err != nil {
		t.Fatal(err)
	}
	var resolved deployment.Plan
	if err := json.Unmarshal(candidate, &resolved); err != nil {
		t.Fatal(err)
	}
	resolved.Specification = withPreviewDatabase(t, claimBytes(t, resolved.Specification), retired.Image)
	resolved = resolved.WithHash()
	execSQL(t, h.hungBuild, "INSERT INTO visual_plans(id,workspace_id,environment_id,plan,host_review) VALUES($1,$2,$3,$4,false)", plan, h.ws, env, claimBytes(t, resolved))
	execSQL(t, h.hungBuild, "UPDATE execution_operations SET state='succeeded' WHERE id=$1", operation)
	// One pass drops the plan, and the next promotes the build again. The dropped plan leaves the
	// request due, so a sweep may take either step before an announced pass.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var next *uuid.UUID
		if err := h.f.st.Pool.QueryRow(t.Context(), "SELECT plan_id FROM preview_requests WHERE id=$1", preview.Id).Scan(&next); err != nil {
			t.Fatal(err)
		}
		if next != nil && *next != plan {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the preview did not prepare another plan")
		}
		h.pullRequestHook(t)
	}
	var applied int
	if err := h.f.st.Pool.QueryRow(t.Context(), "SELECT count(*) FROM execution_operations WHERE visual_plan_id=$1", plan).Scan(&applied); err != nil || applied != 0 {
		t.Fatal("the plan of a database on the retired release was applied", applied, err)
	}
	if _, raw = previewDraft(t, h, env); previewDatabaseImage(t, raw) != current.Image {
		t.Fatal("the preview was prepared again off the current release")
	}
}

// previewCreatedOnARetiredRelease starts a preview of a template with a database and rewrites its
// draft as if the preview had been created while an earlier build of the current release was
// current. The preview's build has not been reported yet.
func previewCreatedOnARetiredRelease(t *testing.T, h *hungPreview) (api.PullRequestPreview, uuid.UUID, domain.PostgresRelease, domain.PostgresRelease) {
	t.Helper()
	var password api.SecretVersion
	h.b.call("POST", h.path+"/secrets", map[string]string{"name": "DB_PASSWORD", "value": "template-password-canary"}, 201, &password)
	pg, volume := uuid.New(), uuid.New()
	current, _ := domain.CurrentPostgres(18)
	image := current.Image
	spec := h.spec
	spec.Applications = append(append([]domain.Application{}, spec.Applications...), domain.Application{ID: pg, Name: "Database", Kind: "postgres", Source: domain.ApplicationSource{Kind: "image", Image: &image}, Postgres: &domain.Postgres{Database: "app", Username: "app", PasswordSecretVersionID: password.Id, Roles: domain.PostgresOwner}, Mounts: []domain.VolumeMount{{VolumeID: volume, Target: current.Mount}}})
	spec.Volumes = []domain.Volume{{ID: volume, Name: "Data"}}
	var draft api.Revision
	h.b.call("PUT", h.path+"/draft", map[string]any{"baseRevisionId": h.draft.Id, "specification": spec}, 200, &draft)
	h.policy["baseRevisionId"] = draft.Id
	h.b.call("PUT", h.path+"/preview-policy", map[string]any{"enabled": true, "generation": 0, "configuration": h.policy}, 200, nil)
	preview := approvePreview(t, h, h.path)
	env := *preview.EnvironmentId
	var retired domain.PostgresRelease
	for _, r := range domain.PostgresReleases() {
		if r.Major() == 18 && r.Retired() && r.Version == current.Version {
			retired = r
		}
	}
	if retired.Image == "" {
		t.Fatal("PostgreSQL 18 has no earlier build to retire")
	}
	// The preview was created while the earlier build was current.
	revision, raw := previewDraft(t, h, env)
	created := withPreviewDatabase(t, raw, retired.Image)
	stored := uuid.New()
	execSQL(t, h.hungBuild, "INSERT INTO specification_revisions(workspace_id,environment_id,id,author_id,specification,content_hash) VALUES($1,$2,$3,$4,$5,$6)", h.ws, env, stored, h.f.owner, claimBytes(t, created), make([]byte, 32))
	execSQL(t, h.hungBuild, "UPDATE environments SET draft_revision_id=$1 WHERE id=$2 AND draft_revision_id=$3", stored, env, revision)
	return preview, env, current, retired
}

// A preview host whose agent does not know the current release yet waits for its update rather
// than failing every pass: promotion moves the database to that release, and the refusal is
// recorded until the agent lists it.
func TestPreviewMovedToANewReleaseWaitsForTheAgentUpdate(t *testing.T) {
	h := newHungPreview(t)
	preview, _, current, _ := previewCreatedOnARetiredRelease(t, h)
	capabilities := h.enrolled.Capabilities
	outdated := capabilities
	var known []string
	for _, image := range *capabilities.PostgresReleases {
		if image != current.Image {
			known = append(known, image)
		}
	}
	outdated.PostgresReleases = &known
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/heartbeat", h.token, api.AgentHeartbeat{Capabilities: outdated, Preflight: h.enrolled.Preflight}, 200, nil)
	reportPreviewBuild(t, h)
	refused := h.waitPreview(t, "failed")
	if refused.Note != "Preview was not deployed: Update the agent on Preview host before running PostgreSQL "+current.Name()+" there: its agent does not know that release."+environmentRetry {
		t.Fatalf("the preview's note is %q", refused.Note)
	}
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/heartbeat", h.token, api.AgentHeartbeat{Capabilities: capabilities, Preflight: h.enrolled.Preflight}, 200, nil)
	previewPass(t, h, preview)
	h.waitPreview(t, "deploying")
}

// previewDraft returns the preview environment's draft revision and its specification.
func previewDraft(t *testing.T, h *hungPreview, env uuid.UUID) (uuid.UUID, []byte) {
	t.Helper()
	var id uuid.UUID
	var raw []byte
	if err := h.f.st.Pool.QueryRow(t.Context(), "SELECT r.id,r.specification FROM environments e JOIN specification_revisions r ON r.workspace_id=e.workspace_id AND r.environment_id=e.id AND r.id=e.draft_revision_id WHERE e.id=$1", env).Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	return id, raw
}

// withPreviewDatabase returns the specification with its managed database on image.
func withPreviewDatabase(t *testing.T, raw []byte, image string) domain.Specification {
	t.Helper()
	spec, _, err := domain.ParseSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	for i := range spec.Applications {
		if spec.Applications[i].Postgres != nil {
			spec.Applications[i].Source.Image = &image
		}
	}
	return spec
}

func previewDatabaseImage(t *testing.T, raw []byte) string {
	t.Helper()
	spec, _, err := domain.ParseSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range spec.Applications {
		if a.Postgres != nil {
			return *a.Source.Image
		}
	}
	t.Fatal("the preview has no database")
	return ""
}
