-- name: DuePreviewPolicies :many
-- unscoped: the preview sweep spans workspaces. It takes every workspace's oldest due
-- policy before any workspace's second, so a backlog in one does not take another's slots.
-- The outer filter applies to the row as locked, which may have changed since the snapshot.
WITH due AS (
    SELECT id,next_discovery_at,row_number() OVER (PARTITION BY workspace_id ORDER BY next_discovery_at,id) AS turn
    FROM preview_policies WHERE enabled AND next_discovery_at<=now()
)
SELECT p.id,p.workspace_id FROM preview_policies p JOIN due ON due.id=p.id
WHERE p.enabled AND p.next_discovery_at<=now()
ORDER BY due.turn,due.next_discovery_at,due.id LIMIT 10 FOR UPDATE OF p SKIP LOCKED;

-- name: DuePreviewRequests :many
-- unscoped: the preview sweep spans workspaces. It takes every workspace's oldest due
-- request before any workspace's second, so a backlog in one does not take another's slots.
-- The outer filter applies to the row as locked, which may have changed since the snapshot.
WITH due AS (
    SELECT id,next_check_at,row_number() OVER (PARTITION BY workspace_id ORDER BY next_check_at,id) AS turn
    FROM preview_requests WHERE state<>'deleted' AND next_check_at<=now()
)
SELECT r.id,r.workspace_id FROM preview_requests r JOIN due ON due.id=r.id
WHERE r.state<>'deleted' AND r.next_check_at<=now()
ORDER BY due.turn,due.next_check_at,due.id LIMIT 20 FOR UPDATE OF r SKIP LOCKED;

-- name: PreviewHost :one
-- The host a request's preview runs on: where allocation placed its environment's unit. That was
-- its policy's host then, and a policy can't change host while it has an allocated preview, but
-- offline recovery can keep a copy of the policy naming a host the policy has left since. A request
-- without an environment has nothing on any host and answers to its policy's host.
-- RequestPolicyPreviewCleanup picks the same host for each request.
SELECT COALESCE((SELECT u.server_id FROM deployment_units u WHERE u.workspace_id = @workspace_id AND u.environment_id = sqlc.narg(environment_id)::uuid AND u.primary_unit),@policy_host::uuid)::uuid AS server_id;

-- name: ReleaseRevokedHostPreviews :many
-- Once a host is revoked nothing it says can be accepted, so the previews it runs could never be
-- confirmed removed and would hold their slots for good. Only allocated previews hold a slot. A
-- preview runs where allocation placed its environment's unit, on its policy's host, and a policy
-- can't change host while it has one. Matching the unit rather than the policy also holds when
-- offline recovery keeps a copy of the policy that names a host the policy has since left.
-- Management's runtime records stay as last known, but ServerControllerInventory no longer expects
-- them on the host.
UPDATE preview_requests r SET state='deleted',note = @note,released_by_revocation=true,cleanup_at=NULL,updated_at=now(),next_check_at=now()+interval '1 day'
WHERE r.workspace_id = @workspace_id AND r.environment_id IS NOT NULL AND r.state<>'deleted'
    AND EXISTS(SELECT 1 FROM deployment_units u WHERE u.workspace_id=r.workspace_id AND u.environment_id=r.environment_id AND u.server_id = @server_id::uuid)
RETURNING r.environment_id::uuid AS environment_id;

-- name: WithdrawRevokedHostPreviewApprovals :exec
-- An approved fork commit may be what compromised the host. Fork approvals are bound to the policy
-- generation, so advancing it means neither renewal nor a move runs one again without approval.
UPDATE preview_policies SET generation=generation+1,note = @note
WHERE workspace_id = @workspace_id AND server_id = @server_id;

-- name: DelayPreviewDiscovery :exec
-- Discovery waits a cycle while its workspace has a backlog of request jobs.
UPDATE preview_policies SET next_discovery_at = now() + interval '5 minutes' WHERE workspace_id = @workspace_id AND id = @id;

-- name: PreviewApproverHolds :one
-- Whether an owner's approval to run previews, or to clean one up, on server still holds: the
-- check every standing approval makes, and the server is still the preview host it was approved
-- for, with the controller generation it had then.
SELECT (policy_approver_holds(@workspace_id::uuid, @actor_id::uuid, @auth_version::bigint, true)
    AND EXISTS(SELECT 1 FROM servers s WHERE s.workspace_id = @workspace_id::uuid AND s.id = @server_id::uuid
        AND s.controller_generation = @controller_generation::bigint AND s.preview_only AND s.role = 'combined'
        AND NOT s.revoked AND NOT s.awaiting_transfer AND COALESCE((s.capabilities->>'previews')::boolean,false)))::boolean;

-- name: PreviewForkApproval :one
-- A fork commit's approval counts only while the owner who gave it is still one with the same
-- authentication version; otherwise it reads as no approval.
SELECT CASE WHEN held THEN approved_head ELSE '' END::text AS head,
    CASE WHEN held THEN approved_repository ELSE 0 END::bigint AS repository,
    CASE WHEN held THEN approved_generation ELSE 0 END::bigint AS generation
FROM preview_requests, LATERAL (SELECT policy_approver_holds(workspace_id,approved_by,approved_auth_version,true) AS held) approval
WHERE workspace_id = @workspace_id AND id = @id;

-- name: DeleteEndedPreviewSecretVersions :exec
-- A preview environment's copies of its template's secret values are kept only while an open request
-- names it: its cleanup or release deletes them as it ends the request. Recovery can end a request
-- whose restored copy was open, and merging never deletes, so it removes the copies this way.
DELETE FROM secret_versions v USING secrets s, environments e
WHERE s.workspace_id = @workspace_id AND v.workspace_id=s.workspace_id AND v.secret_id=s.id
    AND e.workspace_id=s.workspace_id AND e.id=s.environment_id AND e.purpose='preview'
    AND NOT EXISTS(SELECT 1 FROM preview_requests r WHERE r.workspace_id=e.workspace_id AND r.environment_id=e.id AND r.state<>'deleted');

-- name: DeleteEndedPreviewSecrets :exec
DELETE FROM secrets s USING environments e
WHERE s.workspace_id = @workspace_id AND e.workspace_id=s.workspace_id AND e.id=s.environment_id AND e.purpose='preview'
    AND NOT EXISTS(SELECT 1 FROM preview_requests r WHERE r.workspace_id=e.workspace_id AND r.environment_id=e.id AND r.state<>'deleted');

-- name: ReleaseEndedPreviewRouteClaims :exec
-- A preview's cleanup releases its hostnames and ports as it ends the request, once its host confirms
-- the removal. Revoking its host ends the request without that, and keeps them: the host may still
-- serve them, and nothing is planned there again. Only those two end a request that was given an
-- environment. A revoked preview host is used again only once it shows it no longer has the preview:
-- renewal enrolls it as a clean machine, and a transfer's inventory must leave out every preview no
-- open request names (ServerControllerInventory). Recovery can end a request whose restored copy was
-- open, and merging never deletes, so it releases them this way on every host that isn't revoked.
-- That proof completes the enrollment that renews or transfers the host, which releases them this
-- way on that host alone (server_id): another host's renewal code may be issued but not yet used.
DELETE FROM route_claims c USING environments e, servers s
WHERE c.workspace_id = @workspace_id AND e.workspace_id=c.workspace_id AND e.id=c.environment_id AND e.purpose='preview'
    AND s.workspace_id=c.workspace_id AND s.id=c.server_id AND NOT s.revoked
    AND (sqlc.narg(server_id)::uuid IS NULL OR c.server_id = sqlc.narg(server_id)::uuid)
    AND NOT EXISTS(SELECT 1 FROM preview_requests r WHERE r.workspace_id=e.workspace_id AND r.environment_id=e.id AND r.state<>'deleted');

-- name: ReleaseEndedPreviewVolumes :exec
-- As ReleaseEndedPreviewRouteClaims, for the volumes a preview's cleanup deletes. A volume whose unit
-- is on a revoked host stays listed, as for anything a revoked host ran. Its row stays, binding the
-- volume to its environment, so no other environment's plan can mount what the host may still hold.
UPDATE managed_volumes v SET deleted=true FROM environments e
WHERE v.workspace_id = @workspace_id AND NOT v.deleted AND e.workspace_id=v.workspace_id AND e.id=v.environment_id AND e.purpose='preview'
    AND NOT EXISTS(SELECT 1 FROM preview_requests r WHERE r.workspace_id=e.workspace_id AND r.environment_id=e.id AND r.state<>'deleted')
    AND NOT EXISTS(SELECT 1 FROM deployment_units u JOIN servers s ON s.workspace_id=u.workspace_id AND s.id=u.server_id WHERE u.workspace_id=v.workspace_id AND u.id=v.unit_id AND s.revoked)
    AND (sqlc.narg(server_id)::uuid IS NULL OR EXISTS(SELECT 1 FROM deployment_units u WHERE u.workspace_id=v.workspace_id AND u.id=v.unit_id AND u.server_id = sqlc.narg(server_id)::uuid));

-- name: PreviewRefusalHost :one
-- What a preview step reads of its host that an agent update or a revocation changes: the
-- capabilities its agent last advertised, as a digest, and whether it is revoked.
SELECT md5(capabilities::text)::text AS capabilities, revoked FROM servers WHERE workspace_id = @workspace_id AND id = @id;

-- name: PreviewRefusalEnvironment :one
-- What a preview's build or promotion reads of its environment that an owner or a deployment
-- changes: its state, its draft and applied revisions, and, as a digest, each of its secrets'
-- versions with whether the secret is retired, the version is erased and its length is measured.
-- The runtime-secret check chooses what it searches for from these.
SELECT e.state::text AS state, e.draft_revision_id, e.applied_revision_id,
 (SELECT md5(COALESCE(string_agg(v.id::text || ':' || (s.retired_at IS NULL)::text || ':' || (v.erased_at IS NULL)::text || ':' || COALESCE(v.plaintext_bytes::text, ''), ',' ORDER BY v.id), ''))
  FROM secret_versions v JOIN secrets s ON s.workspace_id = v.workspace_id AND s.id = v.secret_id
  WHERE s.workspace_id = e.workspace_id AND s.environment_id = e.id)::text AS secrets
FROM environments e WHERE e.workspace_id = @workspace_id AND e.id = @id;

-- name: RefusePreviewStep :exec
-- Fails a request whose step was refused for good, recording the step's key and the reason.
UPDATE preview_requests SET state = 'failed', note = @note, refused_key = @refused_key, refusal_note = @note, updated_at = now(), next_check_at = now() + interval '5 minutes'
WHERE workspace_id = @workspace_id AND id = @id;

-- name: ReplanPreview :exec
-- Drops a preview's resolved plan, which a pin bump made unappliable, so the next pass promotes its
-- build again.
UPDATE preview_requests SET plan_id = NULL, state = 'deploying', note = @note, updated_at = now(), next_check_at = now()
WHERE workspace_id = @workspace_id AND id = @id;
