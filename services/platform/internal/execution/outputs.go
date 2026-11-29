package execution

import (
	"context"
	"encoding/json/v2"
	"slices"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/google/uuid"
)

// requireAgentSupport refuses a specification the server's agent cannot run: named service
// outputs it has not negotiated, a PostgreSQL release it does not know, or a database in the
// owner model it would run as before.
func requireAgentSupport(ctx context.Context, q db.DBTX, ws, server uuid.UUID, spec domain.Specification) error {
	if err := requirePostgresReleases(ctx, q, ws, server, spec); err != nil {
		return err
	}
	if err := requirePostgresOwnerRole(ctx, q, ws, server, spec); err != nil {
		return err
	}
	if !domain.UsesServiceOutputs(spec) {
		return nil
	}
	var supported bool
	if err := q.QueryRow(ctx, "SELECT COALESCE((capabilities->>'serviceOutputs')::boolean,false) FROM servers WHERE workspace_id=$1 AND id=$2", ws, server).Scan(&supported); err != nil {
		return err
	}
	if !supported {
		return domain.Invalid("server.capabilities.serviceOutputs")
	}
	return nil
}

// postgresReleasesField marks a refusal an agent update clears.
const postgresReleasesField = "server.capabilities.postgresReleases"

// firstPostgresPins are the images agents from before the release list shipped with, the first
// pins of 17.10 and 18.4. Such an agent knows these exact images and would refuse any other as an
// invalid plan, a later build of the same version included.
var firstPostgresPins = []string{
	"postgres:17.10-alpine3.23@sha256:8189a1f6e40904781fc9e2612687877791d21679866db58b1de996b31fc312e4",
	"postgres:18.4-alpine3.23@sha256:996d0920e4ff9df1fc19dacb904492f3c1ec0ec1cc338f0ad7123be7731c5f5e",
}

// knownToEveryAgent reports whether every agent that runs managed databases knows the release,
// whether or not it lists its releases.
func knownToEveryAgent(release domain.PostgresRelease) bool {
	return slices.Contains(firstPostgresPins, release.Image)
}

// requirePostgresReleases refuses a managed database on a PostgreSQL release the server's agent
// does not know. An agent from before the release list knows only firstPostgresPins.
func requirePostgresReleases(ctx context.Context, q db.DBTX, ws, server uuid.UUID, spec domain.Specification) error {
	var known []string
	for _, a := range spec.Applications {
		if a.Postgres == nil || a.Source.Image == nil {
			continue
		}
		release, ok := domain.PostgresReleaseOf(*a.Source.Image)
		if !ok || knownToEveryAgent(release) {
			continue
		}
		if known == nil {
			raw, err := db.New(q).ServerCapabilities(ctx, db.ServerCapabilitiesParams{WorkspaceID: ws, ID: server})
			if err != nil {
				return err
			}
			var capabilities api.AgentCapabilities
			if json.Unmarshal(raw, &capabilities) != nil || capabilities.PostgresReleases == nil {
				known = []string{}
			} else {
				known = *capabilities.PostgresReleases
			}
		}
		if !slices.Contains(known, release.Image) {
			name, err := db.New(q).ServerName(ctx, db.ServerNameParams{WorkspaceID: ws, ID: server})
			if err != nil {
				return err
			}
			return &domain.Error{Code: "invalid_input", Message: "Update the agent on " + name + " before running PostgreSQL " + release.Name() + " there: its agent does not know that release.", Fields: []string{postgresReleasesField}}
		}
	}
	return nil
}

// postgresOwnerRoleField marks a refusal an agent update clears.
const postgresOwnerRoleField = "server.capabilities.postgresOwnerRole"

// requirePostgresOwnerRole refuses a managed database in the owner model on a server whose agent
// would run its database user as the cluster's superuser. An agent from before the owner model
// drops the field it doesn't know, so its plan's digest wouldn't match either.
func requirePostgresOwnerRole(ctx context.Context, q db.DBTX, ws, server uuid.UUID, spec domain.Specification) error {
	if !slices.ContainsFunc(spec.Applications, func(a domain.Application) bool { return a.Postgres != nil && a.Postgres.Owner() }) {
		return nil
	}
	raw, err := db.New(q).ServerCapabilities(ctx, db.ServerCapabilitiesParams{WorkspaceID: ws, ID: server})
	if err != nil {
		return err
	}
	var capabilities api.AgentCapabilities
	if json.Unmarshal(raw, &capabilities) == nil && capabilities.PostgresOwnerRole != nil && *capabilities.PostgresOwnerRole {
		return nil
	}
	name, err := db.New(q).ServerName(ctx, db.ServerNameParams{WorkspaceID: ws, ID: server})
	if err != nil {
		return err
	}
	return &domain.Error{Code: "invalid_input", Message: "Update the agent on " + name + " before running a managed database there: its agent would make the database user PostgreSQL's superuser.", Fields: []string{postgresOwnerRoleField}}
}

// requireMemberSupport checks a cross-host member's agent, which validates the whole
// specification, not only what it runs. The primary's own check comes earlier.
func requireMemberSupport(ctx context.Context, q db.DBTX, ws, server, primary uuid.UUID, spec domain.Specification) error {
	if server == primary {
		return nil
	}
	return requireAgentSupport(ctx, q, ws, server, spec)
}
