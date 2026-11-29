package integration

import (
	"encoding/json/v2"
	"testing"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/google/uuid"
)

// Revocation released the host's previews without anything confirming their removal, so renewing
// it must not let it carry on beside unmanaged copies of them. An approved fork commit may be what
// compromised it, so the renewed host doesn't run it again unapproved. An ordinary server's renewal
// still needs the same machine.
func TestRenewingARevokedPreviewHostNeedsACleanHost(t *testing.T) {
	h := newHungPreview(t)
	var policy api.PreviewPolicy
	h.b.call("PUT", h.path+"/preview-policy", map[string]any{"enabled": true, "generation": 0, "configuration": h.policy}, 200, &policy)
	approvePreview(t, h, h.path)
	ordinary, ordinaryInput, _ := enrollment(t, h.f, h.b, h.ws, "deployment")
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", ordinaryInput, 200, nil)
	renew := func(server uuid.UUID, in api.AgentEnrollment) api.AgentEnrollment {
		t.Helper()
		h.b.call("POST", h.prefix+"/servers/"+server.String()+"/revoke", nil, 204, nil)
		var renewed api.Enrollment
		h.b.call("POST", h.prefix+"/servers/"+server.String()+"/enrollment", nil, 201, &renewed)
		in.Token = renewed.Token
		in.Credential, _ = credentialToken()
		return in
	}

	preview := renew(h.server, h.enrolled)
	preview.Preflight.ExistingContainers = 1
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", preview, 400, nil)
	preview.Preflight.ExistingContainers = 0
	preview.MachineId = uuid.New()
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", preview, 200, nil)
	previewEvent(t, h, policy.Id)
	if after := previewAt(t, h, h.path); after.State != "approval_required" {
		t.Fatal("the renewed host ran a fork approved before its revocation", after.State, after.Note)
	}

	in := renew(ordinary.Server.Id, ordinaryInput)
	other := in
	other.MachineId = uuid.New()
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", other, 401, nil)
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
}

// A cleanup the revoked host finished but never reported comes back as a receipt when it enrolls
// with a restored management. The revocation already released that preview, and nothing the host
// says may change what the owner was told.
func TestRevokedPreviewHostCannotConfirmARemovalLater(t *testing.T) {
	h := newHungPreview(t)
	ctx := t.Context()
	var policy api.PreviewPolicy
	h.b.call("PUT", h.path+"/preview-policy", map[string]any{"enabled": true, "generation": 0, "configuration": h.policy}, 200, &policy)
	preview := readyPreview(t, h)
	h.b.call("POST", h.path+"/previews/"+preview.Id.String()+"/actions", map[string]any{"action": "cleanup", "head": preview.Head, "headRepository": preview.HeadRepository}, 200, nil)
	waitPreviewAt(t, h, h.path, "deleting")
	cleanup := nextPreviewCommand(t, h)

	h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/revoke", nil, 204, nil)
	released := previewAt(t, h, h.path)
	if released.State != "deleted" || released.Note == "" {
		t.Fatal("revocation didn't release the preview", released.State, released.Note)
	}
	// The owner's cleanup request can no longer be authorized, which must not take the slot back.
	previewEvent(t, h, policy.Id)
	if after := previewAt(t, h, h.path); after.State != released.State || after.Note != released.Note {
		t.Fatal("a provider event took back the released preview's slot", after.State, after.Note)
	}
	runtime := func() map[string]string {
		t.Helper()
		rows, err := h.f.st.Pool.Query(ctx, "SELECT r.unit_id,p.plan FROM visual_runtime r JOIN visual_plans p ON p.id=r.plan_id WHERE r.workspace_id=$1 AND r.server_id=$2", h.ws, h.server)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		units := map[string]string{}
		for rows.Next() {
			var unit uuid.UUID
			var raw []byte
			var plan deployment.Plan
			if err = rows.Scan(&unit, &raw); err != nil || json.Unmarshal(raw, &plan) != nil {
				t.Fatal("runtime row", err)
			}
			units[unit.String()] = plan.PrimaryPlan().Hash
		}
		return units
	}
	units := runtime()
	if len(units) != 1 {
		t.Fatal("the released preview's runtime record", units)
	}

	if err := h.f.st.PrepareRecovery(ctx, h.server, 1); err != nil {
		t.Fatal(err)
	}
	var ticket api.TransferTicket
	h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/transfer", nil, 201, &ticket)
	in := h.enrolled
	in.Credential, _ = credentialToken()
	in.Token, in.ControllerGeneration = ticket.Token, &ticket.Generation
	// A host that still lists the released preview isn't clean.
	in.Inventory = &api.ControllerInventory{Units: units, Schedules: map[string]int64{}}
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 409, nil)
	// An agent that finished the cleanup dropped the unit and kept only the receipt.
	receipts := []api.PreviewCleanupReceipt{{OperationId: cleanup.Id, Digest: cleanup.PlanHash}}
	in.Inventory = &api.ControllerInventory{Units: map[string]string{}, Schedules: map[string]int64{}, PreviewCleanups: &receipts}
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 200, nil)

	if after := previewAt(t, h, h.path); after.State != released.State || after.Note != released.Note {
		t.Fatal("the revoked host's receipt changed the released preview", after.State, after.Note)
	}
	var outcome *string
	if err := h.f.st.Pool.QueryRow(ctx, "SELECT runtime_outcome FROM execution_operations WHERE id=$1", cleanup.Id).Scan(&outcome); err != nil || outcome != nil {
		t.Fatal("the receipt recorded a removal nobody can confirm", outcome, err)
	}
	if got := runtime(); len(got) != len(units) {
		t.Fatal("the receipt retired management's runtime record", got)
	}
}

// heldPreviewRows gives the preview at h.path a hostname on its host and a volume, as admitting it
// does, so revoking the host holds them, and returns its environment.
func heldPreviewRows(t *testing.T, h *hungPreview, preview api.PullRequestPreview) uuid.UUID {
	t.Helper()
	env := *preview.EnvironmentId
	for _, statement := range []string{
		`INSERT INTO route_claims(server_id,claim,workspace_id,environment_id) VALUES($3,'http:'||$2::uuid||'.example.test',$1,$2) ON CONFLICT DO NOTHING`,
		`INSERT INTO managed_volumes(workspace_id,environment_id,unit_id,id) SELECT workspace_id,environment_id,id,gen_random_uuid() FROM deployment_units WHERE workspace_id=$1 AND environment_id=$2 AND server_id=$3`,
	} {
		if _, err := h.f.st.Pool.Exec(t.Context(), statement, h.ws, env, h.server); err != nil {
			t.Fatal(statement, err)
		}
	}
	return env
}

// previewRowsHeld reports whether env still holds hostnames on h's host and volumes, and whether
// the ingress effect for that host names it.
func previewRowsHeld(t *testing.T, h *hungPreview, env uuid.UUID) (claims, volumes int64, routed bool) {
	t.Helper()
	claims = claimCounter(t, h.f, `SELECT count(*) FROM route_claims WHERE workspace_id=$1 AND environment_id=$2 AND server_id=$3`, h.ws, env, h.server)
	volumes = claimCounter(t, h.f, `SELECT count(*) FROM managed_volumes WHERE workspace_id=$1 AND environment_id=$2 AND NOT deleted`, h.ws, env)
	rows, err := db.New(h.f.st.Pool).ServerRoutedEnvironments(t.Context(), db.ServerRoutedEnvironmentsParams{WorkspaceID: h.ws, ServerID: h.server})
	if err != nil {
		t.Fatal(err)
	}
	var name string
	if err = h.f.st.Pool.QueryRow(t.Context(), `SELECT name FROM environments WHERE id=$1`, env).Scan(&name); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		routed = routed || row.Environment == name
	}
	return claims, volumes, routed
}

// Revoking a preview host keeps the hostnames, ports and volumes of the previews it released, since
// the host may still have them. Renewing it as a clean machine shows it doesn't, so they're released
// and its ingress no longer names the preview. The volume's row stays its environment's, so no other
// environment can mount what an earlier disk kept. A renewal refused for an unclean host releases
// nothing.
func TestRenewingARevokedPreviewHostReleasesItsPreviewsRoutesAndVolumes(t *testing.T) {
	h := newHungPreview(t)
	h.b.call("PUT", h.path+"/preview-policy", map[string]any{"enabled": true, "generation": 0, "configuration": h.policy}, 200, nil)
	env := heldPreviewRows(t, h, readyPreview(t, h))
	h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/revoke", nil, 204, nil)
	if claims, volumes, routed := previewRowsHeld(t, h, env); claims != 1 || volumes != 1 || !routed {
		t.Fatal("revoking the host didn't keep the released preview's hostname and volume", claims, volumes, routed)
	}

	var renewed api.Enrollment
	h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/enrollment", nil, 201, &renewed)
	in := h.enrolled
	in.Token = renewed.Token
	in.Credential, _ = credentialToken()
	in.MachineId = uuid.New()
	in.Preflight.ExistingContainers = 1
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 400, nil)
	if claims, volumes, routed := previewRowsHeld(t, h, env); claims != 1 || volumes != 1 || !routed {
		t.Fatal("a renewal refused for an unclean host released the preview's hostname or volume", claims, volumes, routed)
	}

	in.Preflight.ExistingContainers = 0
	agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
	if claims, volumes, routed := previewRowsHeld(t, h, env); claims != 0 || volumes != 0 || routed {
		t.Fatal("the clean renewal didn't release the revoked preview's hostname and volume", claims, volumes, routed)
	}
	if claimCounter(t, h.f, `SELECT count(*) FROM managed_volumes WHERE workspace_id=$1 AND environment_id=$2 AND deleted`, h.ws, env) != 1 {
		t.Fatal("releasing the volume gave up its environment's claim on it")
	}
}

// A transfer of a revoked preview host proves what it runs with its inventory, which must leave out
// every preview no open request names. One that still lists the released preview is refused and
// releases nothing. One that matches releases the preview's hostnames and volumes. Whatever the host
// reports, a preview an open request names keeps its own: an inventory that leaves it out doesn't
// match, and one that matches releases only ended previews.
func TestTransferringARevokedPreviewHostReleasesOnlyEndedPreviews(t *testing.T) {
	for _, open := range []bool{false, true} {
		t.Run(map[bool]string{false: "ended", true: "open"}[open], func(t *testing.T) {
			h := newHungPreview(t)
			h.b.call("PUT", h.path+"/preview-policy", map[string]any{"enabled": true, "generation": 0, "configuration": h.policy}, 200, nil)
			preview := readyPreview(t, h)
			env := heldPreviewRows(t, h, preview)
			var unit uuid.UUID
			var raw []byte
			if err := h.f.st.Pool.QueryRow(t.Context(), "SELECT r.unit_id,p.plan FROM visual_runtime r JOIN visual_plans p ON p.id=r.plan_id WHERE r.workspace_id=$1 AND r.environment_id=$2", h.ws, env).Scan(&unit, &raw); err != nil {
				t.Fatal(err)
			}
			var plan deployment.Plan
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			listed := map[string]string{unit.String(): plan.PrimaryPlan().Hash}
			h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/revoke", nil, 204, nil)
			if open {
				// As if the preview came back on this host: the request names its environment again.
				if _, err := h.f.st.Pool.Exec(t.Context(), `UPDATE preview_requests SET state='ready' WHERE id=$1`, preview.Id); err != nil {
					t.Fatal(err)
				}
			}

			if err := h.f.st.PrepareRecovery(t.Context(), h.server, 1); err != nil {
				t.Fatal(err)
			}
			var ticket api.TransferTicket
			h.b.call("POST", h.prefix+"/servers/"+h.server.String()+"/transfer", nil, 201, &ticket)
			in := h.enrolled
			in.Credential, _ = credentialToken()
			in.Token, in.ControllerGeneration = ticket.Token, &ticket.Generation
			// A crafted inventory: the ended preview listed, or the open one left out.
			wrong := map[string]string{}
			if !open {
				wrong = listed
			}
			in.Inventory = &api.ControllerInventory{Units: wrong, Schedules: map[string]int64{}}
			agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 409, nil)
			if claims, volumes, routed := previewRowsHeld(t, h, env); claims != 1 || volumes != 1 || !routed {
				t.Fatal("a refused transfer released the preview's hostname or volume", claims, volumes, routed)
			}

			right := map[string]string{}
			if open {
				right = listed
			}
			in.Inventory = &api.ControllerInventory{Units: right, Schedules: map[string]int64{}}
			agentRequest(t, h.f.server.Client(), h.f.server.URL, "/agent/v1/enroll", "", in, 200, nil)
			claims, volumes, routed := previewRowsHeld(t, h, env)
			if open && (claims != 1 || volumes != 1 || !routed) {
				t.Fatal("the transfer released an open preview's hostname or volume", claims, volumes, routed)
			}
			if !open && (claims != 0 || volumes != 0 || routed) {
				t.Fatal("the clean transfer didn't release the revoked preview's hostname and volume", claims, volumes, routed)
			}
		})
	}
}
