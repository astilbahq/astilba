package execution

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/pipeline"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// promotePreview writes a preview's succeeded build into its draft and plans the draft on the
// preview host. A promotion refused for good is recorded under its key (preview_refusals.go).
func (s *Service) promotePreview(ctx context.Context, tx pgx.Tx, git *gitAnswers, p previewPolicy, r *previewRecord) error {
	id := r.View.Id
	key, err := s.previewPromotionKey(ctx, tx, p, r)
	if err != nil {
		return err
	}
	if key == r.RefusedKey {
		return stillRefused(ctx, tx, p.Workspace, r)
	}
	var raw []byte
	if err = tx.QueryRow(ctx, "SELECT identity FROM build_artifacts WHERE workspace_id=$1 AND environment_id=$2 AND id=$3", p.Workspace, *r.View.EnvironmentId, *r.Build).Scan(&raw); err != nil {
		return err
	}
	var artifact pipeline.Artifact
	if err = json.Unmarshal(raw, &artifact); err != nil {
		return err
	}
	v, err := loadVisualEnvironment(ctx, tx, p.Workspace, p.Project, *r.View.EnvironmentId)
	if err != nil {
		return err
	}
	applied, err := appliedSpecification(ctx, tx, p.Workspace, *r.View.EnvironmentId, v.Applied)
	if err != nil {
		return err
	}
	// Only the revision, and an agent that cannot run it, are refused for good. Planning also
	// refuses on the server's state, such as a preflight that is not ready, which a later pass can
	// find changed.
	var rev uuid.UUID
	why, err := refusedChange(ctx, tx, func(tx pgx.Tx) (err error) {
		if err = promoteSpecification(ctx, &v.Spec, *r.App, artifact); err != nil {
			return err
		}
		domain.RefreshPreviewDatabases(&v.Spec, applied)
		// A database moved to the current release can need an agent update, which the promotion
		// key's host digest notices, as preview creation's check does.
		if err = requirePostgresReleases(ctx, tx, p.Workspace, p.Server, v.Spec); err != nil {
			return err
		}
		rev, err = s.writePipelineRevision(ctx, tx, p.Workspace, *r.View.EnvironmentId, v.Revision, p.Actor, v.Spec)
		return err
	})
	if err != nil {
		return err
	}
	if why != "" {
		return refusePreview(ctx, tx, p.Workspace, id, key, "Preview was not deployed: "+why, true)
	}
	status, err := s.createVisualPlan(ctx, tx, git.keys.inspect, p.Workspace, p.Project, *r.View.EnvironmentId, api.VisualPlanRequest{BaseRevisionId: rev, ServerId: p.Server}, true)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE preview_requests SET plan_id=$2,operation_id=$3,refused_key='',refusal_note='' WHERE id=$1", id, status.ID, status.OperationID); err != nil {
		return err
	}
	return s.previewState(ctx, tx, id, "deploying", "Resolving preview images and runtime state.", time.Minute)
}

// deployPreview applies a preview's resolved plan. A pin bump since the plan was made can retire the
// release a database in it starts on; the plan is then dropped, so the next pass promotes the build
// again and RefreshPreviewDatabases moves the database to the current release.
func (s *Service) deployPreview(ctx context.Context, tx pgx.Tx, p previewPolicy, r *previewRecord) error {
	id := r.View.Id
	// A savepoint keeps a refused apply from leaving partial claims.
	nested, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	op, err := s.applyVisualPlan(ctx, nested, p.Workspace, p.Project, *r.View.EnvironmentId, *r.Plan, uuid.New())
	if err != nil {
		if rollback := nested.Rollback(ctx); rollback != nil {
			return rollback
		}
		var invalid *domain.Error
		if !errors.As(err, &invalid) || !slices.Contains(invalid.Fields, domain.RetiredPostgresField) {
			return err
		}
		return db.New(tx).ReplanPreview(ctx, db.ReplanPreviewParams{WorkspaceID: p.Workspace, ID: id, Note: "Preparing the preview again on the current PostgreSQL release."})
	}
	if err = nested.Commit(ctx); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE preview_requests SET operation_id=$2 WHERE id=$1", id, op.Id); err != nil {
		return err
	}
	return s.previewState(ctx, tx, id, "deploying", "Deploying the verified preview.", time.Minute)
}
