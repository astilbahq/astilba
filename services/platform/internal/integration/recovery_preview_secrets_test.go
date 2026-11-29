package integration

import (
	"slices"
	"strconv"
	"testing"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/pipeline"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
)

// seededPreviews is a template's preview policy on a host, with two open requests, numbers 7 and 8,
// whose preview environments each hold a copy of a secret.
type seededPreviews struct {
	policy       uuid.UUID
	environments string
	envs         [2]uuid.UUID
	requests     [2]uuid.UUID
	secrets      [2]api.SecretVersion
}

func seedPreviews(t *testing.T, f *fixture, b *browser, ws, host uuid.UUID) seededPreviews {
	t.Helper()
	base := "/api/v1/workspaces/" + ws.String() + "/projects"
	var project api.Project
	b.call("POST", base, map[string]string{"name": "Seeded previews"}, 201, &project)
	out := seededPreviews{policy: uuid.New(), environments: base + "/" + project.Id.String() + "/environments"}
	var template api.Environment
	b.call("POST", out.environments, map[string]string{"name": "Template"}, 201, &template)
	connection := pipeline.Connection{ID: uuid.New(), Name: "Repository", Provider: "github", BaseURL: "https://github.com", Repository: "example/application", RepositoryID: 42, Private: true}
	access, _ := stablejson.Marshal(pipeline.Access{API: pipeline.Credential{Password: "dummy-git-token"}})
	cipher, err := keysOf(f.st).Seal(access, pipeline.EncryptionIdentity(ws, connection.ID, "git"))
	if err != nil {
		t.Fatal(err)
	}
	configuration, _ := stablejson.Marshal(connection)
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO git_connections(id,workspace_id,configuration,encrypted_access) VALUES($1,$2,$3,$4)`, []any{connection.ID, ws, configuration, cipher}},
		{`INSERT INTO preview_policies(id,workspace_id,project_id,environment_id,revision_id,application_id,connection_id,server_id,actor_id,auth_version,controller_generation,configuration)
VALUES($1,$2,$3,$4,$5,gen_random_uuid(),$6,$7,$8,1,1,'{}')`, []any{out.policy, ws, project.Id, template.Id, template.DraftRevisionId, connection.ID, host, f.owner}},
	} {
		if _, err = f.st.Pool.Exec(t.Context(), statement.sql, statement.args...); err != nil {
			t.Fatal(statement.sql, err)
		}
	}
	for i, number := range []int{7, 8} {
		out.requests[i], out.envs[i], out.secrets[i] = openPreview(t, f, b, ws, out, number)
	}
	return out
}

// openPreview opens a request for the policy with a preview environment holding a copy of a secret,
// as allocation leaves it: its unit is placed on the policy's host, and purpose is set when an
// environment is created, so the trigger that keeps it from changing is off while it is set here.
func openPreview(t *testing.T, f *fixture, b *browser, ws uuid.UUID, previews seededPreviews, number int) (request, env uuid.UUID, secret api.SecretVersion) {
	t.Helper()
	var created api.Environment
	b.call("POST", previews.environments, map[string]string{"name": "Preview " + strconv.Itoa(number)}, 201, &created)
	b.call("POST", previews.environments+"/"+created.Id.String()+"/secrets", map[string]string{"name": "Copied", "value": "dummy-preview-copy"}, 201, &secret)
	ctx := t.Context()
	conn, err := f.st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	defer conn.Exec(ctx, `SET session_replication_role=DEFAULT`)
	request = uuid.New()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SET session_replication_role=replica`, nil},
		{`UPDATE environments SET purpose='preview' WHERE id=$1`, []any{created.Id}},
		{`SET session_replication_role=DEFAULT`, nil},
		{`UPDATE deployment_units SET server_id=(SELECT server_id FROM preview_policies WHERE id=$2) WHERE environment_id=$1`, []any{created.Id, previews.policy}},
		{`INSERT INTO preview_requests(id,workspace_id,policy_id,number,generation,environment_id,state) VALUES($1,$2,$3,$4,1,$5,'ready')`, []any{request, ws, previews.policy, number, created.Id}},
	} {
		if _, err = conn.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(statement.sql, err)
		}
	}
	return request, created.Id, secret
}

// Recovery from a checkpoint taken before a preview was released and before an environment's purge
// brings back neither the released preview's secret copies, which its release deleted, nor the
// purged environment's secret value, which the purge erased. The secrets of an open preview and of a
// standard environment that the restored database lacks still come back.
func TestRecoveryKeepsReleasedPreviewAndPurgedSecretsGone(t *testing.T) {
	var previews seededPreviews
	var liveSecret, purgedSecret api.SecretVersion
	var purgedPath string
	r := newParticipantRecovery(t, func(f *fixture, b *browser, ws, _ uuid.UUID) {
		previews = seedPreviews(t, f, b, ws, claimUUID(t, f, `SELECT id FROM servers WHERE workspace_id=$1 ORDER BY id LIMIT 1`, ws))
		base := "/api/v1/workspaces/" + ws.String() + "/projects"
		var project api.Project
		b.call("POST", base, map[string]string{"name": "Standard"}, 201, &project)
		environments := base + "/" + project.Id.String() + "/environments"
		for _, env := range []struct {
			name   string
			secret *api.SecretVersion
		}{{"Live", &liveSecret}, {"Retired", &purgedSecret}} {
			var created api.Environment
			b.call("POST", environments, map[string]string{"name": env.name}, 201, &created)
			path := environments + "/" + created.Id.String()
			b.call("POST", path+"/secrets", map[string]string{"name": env.name, "value": "dummy-" + env.name + "-value"}, 201, env.secret)
			if env.name == "Retired" {
				purgedPath = path
			}
		}
	})
	released, open := previews.envs[0], previews.secrets[1]

	// After the checkpoint, the first preview is released as revoking its preview host releases it,
	// and the retired environment is purged. The restored database is from after both, but from
	// before the open preview's and the standard environment's secrets were created.
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM secret_versions v USING secrets s WHERE s.id=v.secret_id AND s.environment_id=$1`, []any{released}},
		{`DELETE FROM secrets WHERE environment_id=$1`, []any{released}},
		{`UPDATE preview_requests SET state='deleted',released_by_revocation=true WHERE id=$1`, []any{previews.requests[0]}},
		{`DELETE FROM secret_versions WHERE id=ANY($1)`, []any{[]uuid.UUID{liveSecret.Id, open.Id}}},
		{`DELETE FROM secrets WHERE id=ANY($1)`, []any{[]uuid.UUID{liveSecret.SecretId, open.SecretId}}},
	} {
		if _, err := r.f.st.Pool.Exec(r.ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(statement.sql, err)
		}
	}
	r.b.call("POST", purgedPath+"/retire", api.EnvironmentLifecycleRequest{ConfirmName: "Retired"}, 201, nil)
	r.b.call("POST", purgedPath+"/purge", api.EnvironmentPurgeRequest{ConfirmName: "Retired", VolumeIds: []uuid.UUID{}}, 201, nil)

	r.recoverAll(t, r.exports(t, claimExport{}))
	if count := claimCounter(t, r.f, `SELECT count(*) FROM secrets WHERE workspace_id=$1 AND environment_id=$2`, r.ws, released); count != 0 {
		t.Fatalf("recovery brought back %d of the released preview's secrets", count)
	}
	if count := claimCounter(t, r.f, `SELECT count(*) FROM secret_versions WHERE workspace_id=$1 AND id=$2`, r.ws, previews.secrets[0].Id); count != 0 {
		t.Fatal("recovery brought back the released preview's secret value")
	}
	if count := claimCounter(t, r.f, `SELECT count(*) FROM secret_versions WHERE workspace_id=$1 AND id=$2 AND encrypted_value IS NULL AND erased_at IS NOT NULL`, r.ws, purgedSecret.Id); count != 1 {
		t.Fatal("recovery brought back the purged environment's secret value")
	}
	for _, live := range []api.SecretVersion{open, liveSecret} {
		if count := claimCounter(t, r.f, `SELECT count(*) FROM secret_versions WHERE workspace_id=$1 AND id=$2 AND encrypted_value IS NOT NULL`, r.ws, live.Id); count != 1 {
			t.Fatal("recovery didn't bring back a live environment's secret", live.Id)
		}
	}
}

// A recovery base leaves out a preview created before its selection cut once no open request names
// it and its request's last change is older than the cut, so it carries neither. Recovery from a
// backup taken before that request ended still ends it, as the base shows it: its slot is free, and
// its environment's key and secret copies are gone. A preview created as long ago whose request was
// open at capture, and one the database opened after the capture, stay open with theirs.
func TestRecoveryEndsAPreviewThatEndedBeforeTheWindow(t *testing.T) {
	var previews seededPreviews
	r := newParticipantRecovery(t, func(f *fixture, b *browser, ws, _ uuid.UUID) {
		previews = seedPreviews(t, f, b, ws, claimUUID(t, f, `SELECT id FROM servers WHERE workspace_id=$1 ORDER BY id LIMIT 1`, ws))
		replicaExec(t, f,
			restoreStatement{`UPDATE environments SET created_at=now()-interval '200 days' WHERE id=ANY($1)`, []any{previews.envs[:]}},
			restoreStatement{`UPDATE preview_requests SET state='deleted',updated_at=now()-interval '200 days' WHERE id=$1`, []any{previews.requests[0]}},
		)
	})
	ended, open := previews.envs[0], previews.envs[1]
	// The restored backup is from before the first request ended.
	replicaExec(t, r.f, restoreStatement{`UPDATE preview_requests SET state='ready',updated_at=now()-interval '250 days' WHERE id=$1`, []any{previews.requests[0]}})
	_, newer, newerSecret := openPreview(t, r.f, r.b, r.ws, previews, 9)
	slots := `SELECT count(*) FROM preview_requests WHERE workspace_id=$1 AND policy_id=$2 AND environment_id IS NOT NULL AND state<>'deleted'`
	keys := `SELECT count(*) FROM environment_keys WHERE workspace_id=$1 AND environment_id=$2 AND state='active'`
	values := `SELECT count(*) FROM secret_versions v JOIN secrets s ON s.workspace_id=v.workspace_id AND s.id=v.secret_id WHERE s.workspace_id=$1 AND s.environment_id=$2 AND v.encrypted_value IS NOT NULL`
	if n := claimCounter(t, r.f, slots, r.ws, previews.policy); n != 3 {
		t.Fatal("the restored backup holds", n, "preview slots, not 3")
	}
	for _, env := range []uuid.UUID{ended, open, newer} {
		if claimCounter(t, r.f, keys, r.ws, env) != 1 || claimCounter(t, r.f, values, r.ws, env) != 1 {
			t.Fatal("the restored backup lacks a preview's key or secret copy", env)
		}
	}

	r.recoverAll(t, r.exports(t, claimExport{}))
	if n := claimCounter(t, r.f, `SELECT count(*) FROM preview_requests WHERE workspace_id=$1 AND id=$2 AND state='deleted' AND note<>''`, r.ws, previews.requests[0]); n != 1 {
		t.Fatal("recovery kept open the request of a preview that ended before the window")
	}
	if n := claimCounter(t, r.f, slots, r.ws, previews.policy); n != 2 {
		t.Fatal("recovery left", n, "preview slots held, not 2")
	}
	if claimCounter(t, r.f, keys, r.ws, ended) != 0 || claimCounter(t, r.f, `SELECT count(*) FROM secrets WHERE workspace_id=$1 AND environment_id=$2`, r.ws, ended) != 0 {
		t.Fatal("recovery kept the ended preview's key or secret copies")
	}
	for env, version := range map[uuid.UUID]uuid.UUID{open: previews.secrets[1].Id, newer: newerSecret.Id} {
		if claimCounter(t, r.f, keys, r.ws, env) != 1 || claimCounter(t, r.f, values+` AND v.id=$3`, r.ws, env, version) != 1 {
			t.Fatal("recovery ended an open preview's key or secret copy", env)
		}
	}
}

// A preview recovery ends releases its hostnames, ports and volumes as its cleanup did, so a
// primary's ingress plan on its host no longer names it, and so does one the database already had
// ended whose host is no longer revoked. On a revoked host they stay listed, as revoking the host
// left them, since the host may still have them. Recovery ends that preview as revoking its host
// does, so the owner is still told to rotate its secrets. An open preview keeps its own.
func TestRecoveryReleasesTheRoutesAndVolumesOfAPreviewItEnds(t *testing.T) {
	var previews seededPreviews
	var host, onRevoked, onRevokedRequest, earlier uuid.UUID
	revoked := uuid.New()
	r := newParticipantRecovery(t, func(f *fixture, b *browser, ws, _ uuid.UUID) {
		host = claimUUID(t, f, `SELECT id FROM servers WHERE workspace_id=$1 ORDER BY id LIMIT 1`, ws)
		previews = seedPreviews(t, f, b, ws, host)
		if _, err := f.st.Pool.Exec(t.Context(), `INSERT INTO servers(id,workspace_id,name,role,preview_only,revoked,revoked_at) VALUES($1,$2,'Revoked previews','combined',true,true,now())`, revoked, ws); err != nil {
			t.Fatal(err)
		}
		onRevokedRequest, onRevoked, _ = openPreview(t, f, b, ws, previews, 10)
		var earlierRequest uuid.UUID
		earlierRequest, earlier, _ = openPreview(t, f, b, ws, previews, 11)
		if _, err := f.st.Pool.Exec(t.Context(), `UPDATE preview_requests SET state='deleted' WHERE id=$1`, earlierRequest); err != nil {
			t.Fatal(err)
		}
		replicaExec(t, f,
			restoreStatement{`UPDATE deployment_units SET server_id=$2 WHERE environment_id=$1`, []any{onRevoked, revoked}},
			restoreStatement{`UPDATE environments SET created_at=now()-interval '200 days' WHERE id=ANY($1)`, []any{[]uuid.UUID{previews.envs[0], previews.envs[1], onRevoked}}},
			restoreStatement{`UPDATE preview_requests SET state='deleted',updated_at=now()-interval '200 days' WHERE id=ANY($1)`, []any{[]uuid.UUID{previews.requests[0], onRevokedRequest}}},
		)
	})
	ended, open := previews.envs[0], previews.envs[1]
	// The restored backup is from before both requests ended, when each preview had been admitted
	// with a hostname and a volume. It also holds those of a preview that had already ended there,
	// on a host renewed since its revocation.
	servers := map[uuid.UUID]uuid.UUID{ended: host, open: host, onRevoked: revoked, earlier: host}
	statements := []restoreStatement{{`UPDATE preview_requests SET state='ready',updated_at=now()-interval '250 days' WHERE id=ANY($1)`, []any{[]uuid.UUID{previews.requests[0], onRevokedRequest}}}}
	for env, server := range servers {
		statements = append(statements,
			restoreStatement{`INSERT INTO route_claims(server_id,claim,workspace_id,environment_id) VALUES($1,'http:'||$2::uuid||'.example.test',$3,$2::uuid)`, []any{server, env, r.ws}},
			restoreStatement{`INSERT INTO managed_volumes(workspace_id,environment_id,unit_id,id) SELECT workspace_id,environment_id,id,gen_random_uuid() FROM deployment_units WHERE workspace_id=$1 AND environment_id=$2`, []any{r.ws, env}},
		)
	}
	replicaExec(t, r.f, statements...)
	routed := func() []string {
		t.Helper()
		rows, err := db.New(r.f.st.Pool).ServerRoutedEnvironments(r.ctx, db.ServerRoutedEnvironmentsParams{WorkspaceID: r.ws, ServerID: host})
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, row := range rows {
			if row.Purpose == "preview" {
				names = append(names, row.Environment)
			}
		}
		return names
	}
	if names := routed(); !slices.Equal(names, []string{"Preview 11", "Preview 7", "Preview 8"}) {
		t.Fatal("the restored backup routes", names, "through the preview host")
	}

	r.recoverAll(t, r.exports(t, claimExport{}))
	if n := claimCounter(t, r.f, `SELECT count(*) FROM preview_requests WHERE workspace_id=$1 AND id=ANY($2) AND state='deleted'`, r.ws, []uuid.UUID{previews.requests[0], onRevokedRequest}); n != 2 {
		t.Fatal("recovery ended", n, "of the two previews that ended before the window, not both")
	}
	claims := `SELECT count(*) FROM route_claims WHERE workspace_id=$1 AND environment_id=$2`
	volumes := `SELECT count(*) FROM managed_volumes WHERE workspace_id=$1 AND environment_id=$2 AND NOT deleted`
	for env, gone := range map[uuid.UUID]string{ended: "a preview it ended", earlier: "a preview that had already ended"} {
		if claimCounter(t, r.f, claims, r.ws, env) != 0 || claimCounter(t, r.f, volumes, r.ws, env) != 0 {
			t.Fatal("recovery kept the hostname or volume of", gone)
		}
	}
	if names := routed(); !slices.Equal(names, []string{"Preview 8"}) {
		t.Fatal("after recovery the preview host routes", names)
	}
	for env, held := range map[uuid.UUID]string{open: "an open preview", onRevoked: "a preview on a revoked host"} {
		if claimCounter(t, r.f, claims, r.ws, env) != 1 || claimCounter(t, r.f, volumes, r.ws, env) != 1 {
			t.Fatal("recovery released the hostname or volume of", held)
		}
	}
	if claimCounter(t, r.f, `SELECT count(*) FROM preview_requests WHERE id=$1 AND NOT released_by_revocation AND note LIKE '%ended before its window%'`, previews.requests[0]) != 1 {
		t.Fatal("the preview recovery ended on a healthy host doesn't say why")
	}
	// As revoking its host would have left it: its note tells the owner to rotate its secrets.
	if claimCounter(t, r.f, `SELECT count(*) FROM preview_requests WHERE id=$1 AND released_by_revocation AND note LIKE '%host was revoked%rotate those secrets%'`, onRevokedRequest) != 1 {
		t.Fatal("the preview recovery ended on a revoked host lost its revocation warning")
	}
}
