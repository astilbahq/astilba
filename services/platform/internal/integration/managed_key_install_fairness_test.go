package integration

import (
	"context"
	"fmt"
	"testing"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
)

// An import can give a workspace any number of active server keys, each listing many installs
// still to make, or installs of policies it doesn't have, with ids that sort first and no install
// looked at yet. The key sweep's pass still installs another workspace's rotated key, rather than
// spending itself on the imported keys, and a key with no install waiting is left for an hour.
func TestImportedKeyInstallsDontHoldUpAnotherWorkspacesInstall(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	var policy backup.Policy
	k.b.call("POST", k.environment(k.first)+"/backup-policies", k.policy(k.first, "Managed", d.Id), 201, &policy)
	old := d.Keys[0]
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/rotate", nil, 204, nil)
	k.run(t, keySweep{})
	k.rotated(t, d.Id, old.Id)

	// The other workspace's keys each list its one policy, which hasn't installed its
	// generation, more times than a pass used to take installs.
	o := k.secondAccount(t)
	crafted := newReportingPolicy(t, k.f, k.b, o.ws, "Crafted")
	ctx := context.Background()
	var account uuid.UUID
	if err := k.f.st.Pool.QueryRow(ctx, `SELECT id FROM backup_storage_accounts WHERE workspace_id=$1`, o.ws).Scan(&account); err != nil {
		t.Fatal(err)
	}
	// From the crafted keys to the claims below, no pass may run: one would take the turns the
	// claims are meant to, and the sweep runs every minute, and again whenever its client is
	// elected.
	start := stopWorkers(t, k.f)
	installs := []map[string]any{}
	for range 25 {
		installs = append(installs, map[string]any{"policy": crafted.policy.ID.String(), "generation": crafted.policy.Generation})
	}
	raw, err := stablejson.Marshal(installs)
	if err != nil {
		t.Fatal(err)
	}
	none, err := stablejson.Marshal([]map[string]any{{"policy": uuid.NewString(), "generation": 1}})
	if err != nil {
		t.Fatal(err)
	}
	for n := range 4 {
		listed := raw
		if n == 3 {
			listed = none
		}
		if _, err = k.f.st.Pool.Exec(ctx, `INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,access_key_id,state,activated_at,encrypted_secret,installs)
			VALUES($1,$2,$3,$4,$5,'server',$6,$7,$8,'active',clock_timestamp(),'\x00'::bytea,$9)`,
			uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n)), o.ws, account, crafted.policy.DestinationID, crafted.server,
			"astilba/"+o.ws.String()+"/", fmt.Sprintf("astilba-crafted-%d", n), fmt.Sprintf("AKIACRAFTED%05d", n), listed); err != nil {
			t.Fatal(err)
		}
	}
	var pending int
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM backup_policies WHERE workspace_id=$1 AND id=$2 AND COALESCE((status->>'generation')::bigint,0) < (configuration->>'generation')::bigint`, o.ws, crafted.policy.ID).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("the crafted keys' policy has installed its generation: %v", err)
	}

	// The claim takes the workspace that has waited longest, whatever keys an import gave another.
	// Here the imported keys came due first: once the other workspace has had a turn, this one's
	// key goes next, ahead of the other's three still due, though they sort first and haven't been
	// looked at. So a pass that had room for only the other workspace's turn leaves this one first
	// for the next.
	if _, err = k.f.st.Pool.Exec(ctx, `UPDATE backup_key_install_turns SET ready_at=clock_timestamp() WHERE workspace_id=$1`, k.ws); err != nil {
		t.Fatal(err)
	}
	tx, err := k.f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for turn, want := range []uuid.UUID{o.ws, k.ws} {
		if ws, key, err := claimKeyInstall(ctx, db.New(tx)); err != nil || ws != want {
			t.Fatalf("turn %d took %s %v, want workspace %s: %v", turn, ws, key, want, err)
		}
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	start()

	// A pass queues the rotated key's install, which the server then takes: one since the claims,
	// such as the restarted workers' start-up sweep, or the one the rotation asked for, if the
	// re-mint finished while that ran. The claims above, rolled back, showed the order a pass takes
	// the turns in.
	b := k.installed(t)
	if b.Installation.Policy.ID != policy.ID || b.Installation.Policy.Generation <= policy.Generation {
		t.Fatalf("installed %s at generation %d, want %s past %d", b.Installation.Policy.ID, b.Installation.Policy.Generation, policy.ID, policy.Generation)
	}
	var rested bool
	if err = k.f.st.Pool.QueryRow(ctx, `SELECT install_next_at > clock_timestamp() + interval '50 minutes' FROM backup_storage_keys WHERE id=$1`, uuid.MustParse("00000000-0000-4000-8000-000000000003")).Scan(&rested); err != nil || !rested {
		t.Fatalf("the key with no install waiting wasn't left for an hour: %v", err)
	}
}
