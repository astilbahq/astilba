package integration

import (
	"strings"
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/google/uuid"
)

// Recovery leaves every server the restored database has and every one its checkpoint carries. A
// server created after the backup is in the checkpoint only, and one added to the restored database
// before recovery is in the database only, so together they can pass the cap even though neither
// does. Recovery refuses that before it changes anything, and takes a workspace that ends at the cap.
func TestRecoveryRefusesToLeaveMoreServersThanAWorkspaceHas(t *testing.T) {
	later := uuid.New()
	r := newParticipantRecovery(t, func(f *fixture, _ *browser, ws, _ uuid.UUID) {
		if _, err := f.st.Pool.Exec(t.Context(), `INSERT INTO servers(id,workspace_id,name,role) VALUES($1,$2,'Created after the backup','deployment')`, later, ws); err != nil {
			t.Fatal(err)
		}
	})
	// The restored backup is from before that server, and servers were added to it up to the cap.
	replicaExec(t, r.f,
		restoreStatement{`DELETE FROM servers WHERE id=$1`, []any{later}},
		restoreStatement{`INSERT INTO servers(id,workspace_id,name,role) SELECT gen_random_uuid(),$1,'Added after the restore '||n,'deployment' FROM generate_series(1,$2::int-(SELECT count(*) FROM servers WHERE workspace_id=$1)::int) n`, []any{r.ws, domain.MaxServers}},
	)
	if n := claimCounter(t, r.f, `SELECT count(*) FROM servers WHERE workspace_id=$1`, r.ws); n != domain.MaxServers {
		t.Fatal("the restored database has", n, "servers")
	}
	exports := r.exports(t, claimExport{})
	in := execution.RecoveryImport{WorkspaceID: r.ws, OwnerID: r.f.owner, HostExports: exports}
	if _, err := r.f.execution.RecoverCrossHost(r.ctx, in); err == nil || !strings.Contains(err.Error(), "101 servers") {
		t.Fatal("recovery offered to leave more servers than a workspace can have:", err)
	}
	if n := claimCounter(t, r.f, `SELECT count(*) FROM servers WHERE workspace_id=$1`, r.ws); n != domain.MaxServers {
		t.Fatal("a refused recovery left", n, "servers")
	}

	replicaExec(t, r.f, restoreStatement{`DELETE FROM servers WHERE id=(SELECT id FROM servers WHERE workspace_id=$1 AND name LIKE 'Added after the restore %' ORDER BY id LIMIT 1)`, []any{r.ws}})
	r.recoverAll(t, exports)
	if n := claimCounter(t, r.f, `SELECT count(*) FROM servers WHERE workspace_id=$1`, r.ws); n != domain.MaxServers {
		t.Fatal("recovery left", n, "servers, not", domain.MaxServers)
	}
}
