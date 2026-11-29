-- name: InsertBackupStorageAccount :exec
INSERT INTO backup_storage_accounts(id,workspace_id,name,aws_account,admin_arn,boundary,encrypted_credential,key_rotation_days)
VALUES(@id,@workspace_id,@name,@aws_account,@admin_arn,@boundary,@encrypted_credential,sqlc.narg(key_rotation_days));

-- name: ListBackupStorageAccounts :many
-- checking is a check asked for and not yet claimed, or one claimed that hasn't reported, given
-- its claim back or lapsed. extra_keys_pending are the keys checks are deleting.
SELECT id,name,aws_account,admin_arn,boundary,generation,peers,key_rotation_days,reported_at,check_error,report,created_at,
    cardinality(deleting_keys)::integer AS extra_keys_pending,
    (checked_at IS NULL OR (reported_claim < check_claim AND coalesce(lapses_at > clock_timestamp(),false)))::bool AS checking
FROM backup_storage_accounts WHERE workspace_id = @workspace_id ORDER BY name,id LIMIT 100;

-- name: BackupStorageAccount :one
SELECT id,workspace_id,name,aws_account,admin_arn,boundary,generation,peers,encrypted_credential,report,deleting_keys
FROM backup_storage_accounts WHERE workspace_id = @workspace_id AND id = @id;

-- name: ReplaceBackupStorageAccountCredential :execrows
-- Only the generation the owner checked against is replaced, so two replacements can't interleave.
-- The boundary stays: every user minted under the account carries it.
UPDATE backup_storage_accounts SET admin_arn = @admin_arn,encrypted_credential = @encrypted_credential,generation=generation+1
WHERE workspace_id = @workspace_id AND id = @id AND generation = @generation;

-- name: SetBackupStorageKeyRotation :execrows
UPDATE backup_storage_accounts SET key_rotation_days = sqlc.narg(key_rotation_days)
WHERE workspace_id = @workspace_id AND id = @id;

-- name: AddBackupStorageAccountPeer :execrows
UPDATE backup_storage_accounts SET peers=array_append(peers,@peer::uuid)
WHERE workspace_id = @workspace_id AND id = @id AND NOT (@peer::uuid = ANY(peers)) AND cardinality(peers) < 16;

-- name: ClaimDueBackupStorageAccountCheck :one
-- unscoped: the account check sweeps every workspace. Claiming moves the account's check a day
-- on before it runs, so a check that fails can't hold the head of the scan, and takes the next
-- check_claim; its result is recorded in the account's own workspace while that claim is still the
-- account's latest. A check that fails in management gives its claim back. One that can't, because
-- it died or the database was away, lapses once the lease, longer than the job may run, passes
-- without a report from that claim. A pass leaves out the accounts it has tried.
--
-- An account asked for is checked once its last report is cooldown old, so however often checks
-- are asked for, each account is checked at most once in that time. A report stamped more than
-- the cooldown ahead of now, as one is once the clock has stepped back further than that, doesn't
-- hold it back; a smaller step only lengthens the wait by the step. Only an unreported claim
-- lapses, so a lapse time a previous release left on a claim it then reported is ignored.
--
-- The claim takes an account of the workspace whose turn came longest ago, or that has had none,
-- and records the turn, so each workspace with a check due has one before any has a second, in a
-- pass and across passes. Within a workspace, an account asked for goes first, then the one due
-- longest.
--
-- Each of the three ways to be due is a range of one index, so a pass with nothing due reads
-- none of the other accounts. They compare with now(), which an index can, unlike clock_timestamp();
-- the claim is a statement of its own, so now() is when it began.
WITH claimed AS (
    UPDATE backup_storage_accounts SET checked_at=clock_timestamp(),check_claim=check_claim+1,
        lapses_at=clock_timestamp() + make_interval(secs => @lease_seconds::float8)
    WHERE id=(SELECT a.id FROM backup_storage_accounts a
        LEFT JOIN backup_account_check_turns t ON t.workspace_id = a.workspace_id
        WHERE ((a.checked_at IS NULL AND (a.reported_at IS NULL
                  OR a.reported_at > now() + make_interval(secs => @cooldown_seconds::float8)
                  OR a.reported_at <= now() - make_interval(secs => @cooldown_seconds::float8)))
              OR a.checked_at < now() - interval '1 day'
              OR (a.lapses_at < now() AND a.reported_claim < a.check_claim))
          AND NOT a.id = ANY(@tried::uuid[])
        ORDER BY t.served_at NULLS FIRST,a.checked_at NULLS FIRST,a.id
        LIMIT 1 FOR UPDATE OF a SKIP LOCKED)
    RETURNING workspace_id,id,check_claim
), turn AS (
    INSERT INTO backup_account_check_turns(workspace_id,served_at) SELECT workspace_id,clock_timestamp() FROM claimed
    ON CONFLICT (workspace_id) DO UPDATE SET served_at = excluded.served_at
)
SELECT workspace_id,id,check_claim FROM claimed;

-- name: LapseUnmarkedBackupStorageAccountClaims :exec
-- unscoped: the account check sweeps every workspace. The previous release's claims have no
-- lapses_at, and it lapsed one that hadn't reported once the lease had passed since checked_at.
-- The check gives such claims that lease before its first pass since management started. Only one
-- management process runs, so any it finds is one whose check died with the process before it.
UPDATE backup_storage_accounts SET lapses_at = checked_at + make_interval(secs => @lease_seconds::float8)
WHERE lapses_at IS NULL AND checked_at IS NOT NULL AND reported_claim < check_claim;

-- name: RequestBackupStorageAccountCheck :exec
UPDATE backup_storage_accounts SET checked_at=NULL WHERE workspace_id = @workspace_id AND id = @id;

-- name: HoldBackupStorageAccountClaim :one
-- Whether the check holding claim may record, locking the account while it does, and the extra
-- access keys being deleted, of which its report carries those it confirmed gone. Only a later
-- claim, whose check read IAM after this one, replaces it, whether that check is still running,
-- has reported or has given its claim back. A request since leaves the claim standing, and the
-- check still records; the check that answers the request reports after it.
SELECT deleting_keys FROM backup_storage_accounts
WHERE workspace_id = @workspace_id AND id = @id AND check_claim = @check_claim FOR UPDATE;

-- name: CountBackupStorageAccountDeletedKey :exec
-- A check is about to delete an extra access key, user/id. It is counted whichever claim the check
-- holds, as a fact about the account, so it is shown until a check confirms it gone, even if this
-- one never reports, and once, however many checks try. The account's row lock orders it with a
-- report's hold, which reads the keys, and its record, which takes off those it confirmed gone.
UPDATE backup_storage_accounts SET deleting_keys = CASE WHEN @key::text = ANY(deleting_keys) THEN deleting_keys
    ELSE array_append(deleting_keys, @key::text) END
WHERE workspace_id = @workspace_id AND id = @id;

-- name: UncountBackupStorageAccountDeletedKey :exec
-- AWS refused to delete a counted key, so it is still there and not being deleted.
UPDATE backup_storage_accounts SET deleting_keys = array_remove(deleting_keys, @key::text)
WHERE workspace_id = @workspace_id AND id = @id;

-- name: RecordBackupStorageAccountCheck :exec
-- The report carries the keys being deleted that the check confirmed gone, read under the claim's
-- hold, which are taken off; any it couldn't confirm, or counted since, stay. A check that failed
-- at AWS while keys are being deleted, which may still work, is due again as one that failed in
-- management is (see ReleaseBackupStorageAccountCheck), rather than a day on, unless a check has
-- been asked for since; any other reaching AWS ends a run of failures. A failed check carries
-- none, so the keys still being deleted are those the hold read.
UPDATE backup_storage_accounts SET check_error = sqlc.narg(check_error),report = @report,reported_at = clock_timestamp(),reported_claim = check_claim,
    lapses_at = NULL,deleting_keys = array(SELECT k FROM unnest(deleting_keys) k WHERE NOT k = ANY(@carried::text[])),
    checked_at = CASE WHEN sqlc.narg(check_error)::text IS NULL OR cardinality(deleting_keys) = 0 OR checked_at IS NULL THEN checked_at
        ELSE clock_timestamp() - interval '1 day' + make_interval(secs => least(60 * power(2, least(check_failures, 6)), 3600)) END,
    check_failures = CASE WHEN sqlc.narg(check_error)::text IS NULL OR cardinality(deleting_keys) = 0 THEN 0 ELSE least(check_failures + 1, 1000) END
WHERE workspace_id = @workspace_id AND id = @id AND generation = @generation AND check_claim = @check_claim;

-- name: ReleaseBackupStorageAccountCheck :exec
-- A check that failed in management, or was stopped, gives its claim back unless a later claim
-- replaced it or it has reported, as a record whose commit failed only to answer may have. A
-- stopped check is asked for again, as it was before it was claimed. A failure is recorded on the
-- account, keeping what the last check found, and the account is due again a minute on, then,
-- after each failure in a row, twice as long, up to an hour, unless a check has been asked for
-- since. A management failure that lasts is then tried hourly, with its alert raised, rather than
-- at every pass.
UPDATE backup_storage_accounts SET
    checked_at = CASE WHEN sqlc.narg(check_error)::text IS NULL OR checked_at IS NULL THEN NULL
        ELSE clock_timestamp() - interval '1 day' + make_interval(secs => least(60 * power(2, least(check_failures, 6)), 3600)) END,
    check_failures = CASE WHEN sqlc.narg(check_error)::text IS NULL THEN check_failures ELSE least(check_failures + 1, 1000) END,
    check_error = coalesce(sqlc.narg(check_error)::text, check_error),
    reported_at = CASE WHEN sqlc.narg(check_error)::text IS NULL THEN reported_at ELSE clock_timestamp() END,
    reported_claim = CASE WHEN sqlc.narg(check_error)::text IS NULL THEN reported_claim ELSE check_claim END,
    lapses_at = NULL
WHERE workspace_id = @workspace_id AND id = @id AND check_claim = @check_claim AND reported_claim < check_claim;

-- name: RevokingFoundBackupStorageKeys :many
-- The found users management is revoking, for the accounts' views.
SELECT account_id,user_name,found_tags,last_error FROM backup_storage_keys
WHERE workspace_id = @workspace_id AND purpose = 'found' AND state = 'revoking'
ORDER BY account_id,user_name LIMIT 1000;

-- name: InsertBackupStorageKey :exec
INSERT INTO backup_storage_keys(id,workspace_id,account_id,destination_id,holder_server_id,purpose,scope,user_name,recovery_request,recovery_policy_id,recovery_snapshot)
VALUES(@id,@workspace_id,@account_id,@destination_id,@holder_server_id,@purpose,@scope,@user_name,sqlc.narg(recovery_request),sqlc.narg(recovery_policy_id),sqlc.narg(recovery_snapshot));

-- name: InsertFoundBackupStorageKey :execrows
-- A user the account check found with no row, latched for the sweep to revoke. A name that already
-- has a row inserts nothing.
INSERT INTO backup_storage_keys(id,workspace_id,account_id,purpose,user_name,found_tags,state)
VALUES(@id,@workspace_id,@account_id,'found',@user_name,@found_tags,'revoking')
ON CONFLICT (user_name) DO NOTHING;

-- name: BackupStorageKey :one
SELECT * FROM backup_storage_keys WHERE workspace_id = @workspace_id AND id = @id;

-- name: ActivateBackupStorageKey :execrows
-- A key becomes active only while it is still minting and its holder isn't revoked: the sweep latches
-- a key before it calls AWS, so a request that outlived its deadline can't activate a key being deleted.
UPDATE backup_storage_keys k SET state='active',activated_at=clock_timestamp(),access_key_id = @access_key_id,encrypted_secret = @encrypted_secret,installs = @installs,recovery_id = sqlc.narg(recovery_id)
FROM servers s
WHERE k.workspace_id = @workspace_id AND k.id = @id AND k.state = 'minting'
    AND s.workspace_id = k.workspace_id AND s.id = k.holder_server_id AND NOT s.revoked;

-- name: LatchBackupStorageKey :execrows
-- revoking is a latch: nothing moves a key back. ClaimDueBackupStorageKey holds back a key latched
-- while minting until no create call for it can still be in flight.
UPDATE backup_storage_keys SET state='revoking',last_error=COALESCE(sqlc.narg(last_error),last_error),
    next_attempt_at=clock_timestamp()
WHERE workspace_id = @workspace_id AND id = @id AND state IN ('minting','active');

-- name: LatchExpiredMintingKeys :execrows
-- unscoped: a key still minting past its deadline was left by a mint that stopped before it could
-- activate or latch the key, such as one cut off by a restart. No create call for it starts after
-- the deadline, and ClaimDueBackupStorageKey still waits five minutes more before revoking it.
UPDATE backup_storage_keys SET state='revoking',last_error=COALESCE(last_error,'timeout'),next_attempt_at=clock_timestamp()
WHERE state = 'minting' AND mint_deadline <= clock_timestamp();

-- name: LatchServerBackupStorageKeys :many
-- A revoked server's keys, except those handed over at its current revocation.
UPDATE backup_storage_keys k SET state='revoking',next_attempt_at=clock_timestamp()
FROM servers s
WHERE k.workspace_id = @workspace_id AND k.holder_server_id = @server_id AND k.state IN ('minting','active')
    AND s.workspace_id = k.workspace_id AND s.id = k.holder_server_id
    AND NOT (s.revoked AND k.handed_over IS NOT NULL AND k.handed_over = s.revocations)
RETURNING k.id;

-- name: HandOverServerBackupStorageKeys :many
-- Binds a revoked server's server keys to its current revocation, for a workspace transfer.
UPDATE backup_storage_keys k SET handed_over=s.revocations
FROM servers s
WHERE k.workspace_id = @workspace_id AND k.holder_server_id = @server_id AND k.purpose = 'server' AND k.state = 'active'
    AND s.workspace_id = k.workspace_id AND s.id = k.holder_server_id AND s.revoked
RETURNING k.id;

-- name: ClaimDueBackupStorageKey :one
-- unscoped: the revocation sweep visits every workspace. Claiming moves the key's next attempt on,
-- so a pass that dies keeps its place without retrying at once; the result is recorded in the
-- key's own workspace. A key that never activated may still have a create call in flight, so it
-- waits until its mint deadline has passed by five minutes; an active key's mint has finished, and
-- a found user was never minted here.
UPDATE backup_storage_keys SET next_attempt_at=clock_timestamp() + interval '2 minutes'
WHERE id=(SELECT k.id FROM backup_storage_keys k
    WHERE k.state = 'revoking' AND k.next_attempt_at <= clock_timestamp()
        AND (k.activated_at IS NOT NULL OR k.purpose = 'found' OR k.mint_deadline + interval '5 minutes' <= clock_timestamp())
        AND k.workspace_id <> ALL(@stalled_workspaces::uuid[])
    ORDER BY k.next_attempt_at,k.id LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING workspace_id,id,account_id,user_name,purpose,encrypted_secret,created_at;

-- name: RecordBackupStorageKeyRevoked :one
UPDATE backup_storage_keys SET state='revoked',revoked_at=clock_timestamp(),last_error=NULL
WHERE workspace_id = @workspace_id AND id = @id AND state = 'revoking'
RETURNING destination_id;

-- name: RecordBackupStorageKeyFailure :exec
-- Failures back off to fifteen minutes and retry for ever.
UPDATE backup_storage_keys SET attempts=attempts+1,last_error = @last_error,
    next_attempt_at=clock_timestamp() + LEAST(interval '15 minutes', interval '30 seconds' * power(2, LEAST(attempts,10)))
WHERE workspace_id = @workspace_id AND id = @id AND state = 'revoking';

-- name: RetryBackupStorageKeys :execrows
UPDATE backup_storage_keys SET next_attempt_at=clock_timestamp()
WHERE workspace_id = @workspace_id AND destination_id = @destination_id AND state = 'revoking';

-- name: RetryAccountBackupStorageKeys :execrows
-- A replaced admin credential retries the account's failing revocations at once.
UPDATE backup_storage_keys SET next_attempt_at=clock_timestamp()
WHERE workspace_id = @workspace_id AND account_id = @account_id AND state = 'revoking';

-- name: DeleteBackupPlaceholder :execrows
-- A destination that never had an active key, once none of its keys is left to revoke, goes with
-- its key rows. None of them was ever delivered, and no policy can use a placeholder.
WITH placeholder AS (
    SELECT d.id FROM backup_destinations d
    WHERE d.workspace_id = @workspace_id AND d.id = @destination_id AND d.account_id IS NOT NULL
        AND NOT EXISTS(SELECT 1 FROM backup_storage_keys k WHERE k.workspace_id = d.workspace_id AND k.destination_id = d.id AND (k.activated_at IS NOT NULL OR k.state <> 'revoked'))
        AND NOT EXISTS(SELECT 1 FROM backup_policies p WHERE p.workspace_id = d.workspace_id AND p.configuration->>'destinationId' = d.id::text)
), keys AS (
    DELETE FROM backup_storage_keys k USING placeholder p WHERE k.workspace_id = @workspace_id AND k.destination_id = p.id
)
DELETE FROM backup_destinations d USING placeholder p WHERE d.workspace_id = @workspace_id AND d.id = p.id;

-- name: CurrentBackupStorageKey :one
-- A managed destination's current key: its newest active server key.
SELECT id,holder_server_id,access_key_id,encrypted_secret FROM backup_storage_keys
WHERE workspace_id = @workspace_id AND destination_id = @destination_id AND purpose = 'server' AND state = 'active'
ORDER BY activated_at DESC,id DESC LIMIT 1;

-- name: RecoveryBackupStorageKey :one
SELECT id,holder_server_id,access_key_id,encrypted_secret FROM backup_storage_keys
WHERE workspace_id = @workspace_id AND recovery_id = @recovery_id AND purpose = 'recovery' AND state = 'active';

-- name: RecoveryStartKey :one
-- The newest start of a recovery with this request key.
SELECT id,state,recovery_id,recovery_policy_id,recovery_snapshot,holder_server_id FROM backup_storage_keys
WHERE workspace_id = @workspace_id AND purpose = 'recovery' AND recovery_request = @recovery_request
ORDER BY created_at DESC,id DESC LIMIT 1;

-- name: LatchEndedRecoveryKeys :many
-- unscoped: the sweep revokes every recovery key whose operation has ended, however it ended.
UPDATE backup_storage_keys k SET state='revoking',next_attempt_at=clock_timestamp()
FROM backup_recoveries r JOIN execution_operations o ON o.workspace_id = r.workspace_id AND o.id = r.operation_id
WHERE k.purpose = 'recovery' AND k.state = 'active' AND r.workspace_id = k.workspace_id AND r.id = k.recovery_id
    AND o.state IN ('succeeded','failed','cancelled')
RETURNING k.workspace_id,k.id;

-- name: SupersededServerKeys :many
-- unscoped: the active server keys whose destination's newest active key has replaced them on
-- their holder. The holder reports every policy generation the newest key's installs carry, or the
-- policy is gone or in an environment whose retirement removed its schedules from the host
-- (retired, purging or purged), so it uses no key. A retired environment restored later installs
-- its policy at that generation, which carries the newest key. A policy's reported generation is
-- compared as JSON rather than cast, and one that isn't a number counts as none reported, so a
-- malformed one leaves only its own key active instead of failing the statement for every
-- workspace. LatchSupersededServerKey reads the same rule again.
SELECT k.workspace_id,k.id
FROM backup_storage_keys k
CROSS JOIN LATERAL (SELECT n.id,n.installs FROM backup_storage_keys n
    WHERE n.workspace_id = k.workspace_id AND n.destination_id = k.destination_id AND n.purpose = 'server' AND n.state = 'active'
    ORDER BY n.activated_at DESC,n.id DESC LIMIT 1) n
WHERE k.purpose = 'server' AND k.state = 'active' AND n.id <> k.id
    AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(n.installs) i
        JOIN backup_policies p ON p.workspace_id = k.workspace_id AND p.id = (i->>'policy')::uuid
        JOIN environments e ON e.workspace_id = p.workspace_id AND e.id = p.environment_id AND e.state IN ('active','retiring')
        WHERE COALESCE(CASE WHEN jsonb_typeof(p.status->'generation') = 'number' THEN p.status->'generation' END,'0'::jsonb) < i->'generation')
ORDER BY k.workspace_id,k.id
LIMIT 1000;

-- name: LatchSupersededServerKey :execrows
-- A key SupersededServerKeys listed, latched as superseded only if it still is by that rule, read
-- again in the key's workspace's turn. The listing is read outside it, so meanwhile the newest key
-- may have been latched, or a policy restored that hasn't installed it, and the key stays active.
UPDATE backup_storage_keys k SET state='revoking',last_error='superseded',next_attempt_at=clock_timestamp()
WHERE k.workspace_id = @workspace_id AND k.id = @id AND k.purpose = 'server' AND k.state = 'active'
    AND EXISTS(SELECT 1 FROM (SELECT n.id,n.installs FROM backup_storage_keys n
            WHERE n.workspace_id = k.workspace_id AND n.destination_id = k.destination_id AND n.purpose = 'server' AND n.state = 'active'
            ORDER BY n.activated_at DESC,n.id DESC LIMIT 1) n
        WHERE n.id <> k.id
            AND NOT EXISTS(SELECT 1 FROM jsonb_array_elements(n.installs) i
                JOIN backup_policies p ON p.workspace_id = k.workspace_id AND p.id = (i->>'policy')::uuid
                JOIN environments e ON e.workspace_id = p.workspace_id AND e.id = p.environment_id AND e.state IN ('active','retiring')
                WHERE COALESCE(CASE WHEN jsonb_typeof(p.status->'generation') = 'number' THEN p.status->'generation' END,'0'::jsonb) < i->'generation'));

-- name: ClaimDueBackupRemint :one
-- unscoped: a managed destination whose server isn't revoked, that once had a key and has none
-- minting, and either has no active one, a renewed server's, or has one the owner asked to replace
-- or that is older than its account's key_rotation_days, as BackupDestinationKeyState reads it.
-- One whose re-mint failed is claimed even once it no longer needs a key, for example after the
-- owner turned rotation off, so its job clears the failure. Claiming pushes its next attempt on
-- before the mint runs.
UPDATE backup_destinations SET remint_next_at=clock_timestamp() + interval '10 minutes'
WHERE id=(SELECT d.id FROM backup_destinations d
    JOIN servers s ON s.workspace_id = d.workspace_id AND s.id = d.server_id AND NOT s.revoked
    JOIN backup_storage_accounts a ON a.workspace_id = d.workspace_id AND a.id = d.account_id
    CROSS JOIN LATERAL (SELECT count(*) FILTER (WHERE k.state = 'active') AS active,count(*) FILTER (WHERE k.state = 'minting') AS minting,
            count(k.activated_at) AS activated,max(k.activated_at) FILTER (WHERE k.state = 'active') AS newest
        FROM backup_storage_keys k WHERE k.workspace_id = d.workspace_id AND k.destination_id = d.id AND k.purpose = 'server') k
    WHERE (d.remint_next_at IS NULL OR d.remint_next_at <= clock_timestamp()) AND k.activated > 0 AND k.minting = 0
        AND (k.active = 0 OR k.active = 1 AND (d.rekey_requested_at > k.newest OR k.newest <= clock_timestamp() - make_interval(hours => 24 * a.key_rotation_days)) OR d.remint_error IS NOT NULL)
    ORDER BY d.remint_next_at NULLS FIRST,d.id LIMIT 1 FOR UPDATE OF d SKIP LOCKED)
RETURNING workspace_id,id;

-- name: BackupDestinationKeyState :one
-- A managed destination's server keys, by ClaimDueBackupRemint's reading: how many are active,
-- minting, or were ever active; whether the owner asked for the newest active one to be replaced;
-- and whether it is older than its account's key_rotation_days.
SELECT k.active::bigint AS active,k.minting::bigint AS minting,k.activated::bigint AS activated,
    COALESCE(d.rekey_requested_at > k.newest,false)::bool AS requested,
    COALESCE(k.newest + make_interval(hours => 24 * a.key_rotation_days) <= clock_timestamp(),false)::bool AS due
FROM backup_destinations d
JOIN backup_storage_accounts a ON a.workspace_id = d.workspace_id AND a.id = d.account_id
CROSS JOIN LATERAL (SELECT count(*) FILTER (WHERE k.state = 'active') AS active,count(*) FILTER (WHERE k.state = 'minting') AS minting,
        count(k.activated_at) AS activated,max(k.activated_at) FILTER (WHERE k.state = 'active') AS newest
    FROM backup_storage_keys k WHERE k.workspace_id = d.workspace_id AND k.destination_id = d.id AND k.purpose = 'server') k
WHERE d.workspace_id = @workspace_id AND d.id = @id;

-- name: RequestBackupRekey :exec
-- The owner's request to replace a destination's key, which the next pass claims.
UPDATE backup_destinations SET rekey_requested_at=clock_timestamp(),remint_next_at=NULL
WHERE workspace_id = @workspace_id AND id = @id AND account_id IS NOT NULL;

-- name: RecordBackupRemintFailure :exec
-- A failed re-mint backs off to an hour.
UPDATE backup_destinations SET remint_attempts=remint_attempts+1,remint_error = @remint_error,
    remint_next_at=clock_timestamp() + LEAST(interval '1 hour', interval '1 minute' * power(2, LEAST(remint_attempts,10)))
WHERE workspace_id = @workspace_id AND id = @id;

-- name: RecordBackupRemint :exec
UPDATE backup_destinations SET remint_attempts=0,remint_error=NULL,remint_next_at=NULL
WHERE workspace_id = @workspace_id AND id = @id;

-- name: ClearServerBackupRemints :exec
-- A revoked server's destinations need no new key until it is renewed, so a failure to make one
-- no longer stands.
UPDATE backup_destinations SET remint_attempts=0,remint_error=NULL,remint_next_at=NULL
WHERE workspace_id = @workspace_id AND server_id = @server_id AND account_id IS NOT NULL;

-- name: RetryBackupRemint :exec
-- The owner's retry starts a failing re-mint on the next pass.
UPDATE backup_destinations SET remint_next_at=NULL
WHERE workspace_id = @workspace_id AND id = @id AND account_id IS NOT NULL AND remint_error IS NOT NULL;

-- name: ManagedBackupDestination :one
SELECT d.configuration,d.server_id,d.account_id FROM backup_destinations d
WHERE d.workspace_id = @workspace_id AND d.id = @id AND d.account_id IS NOT NULL;

-- name: DestinationPolicyGenerations :many
-- The policies on a destination, for a re-mint's generation bump.
SELECT id,environment_id,configuration,COALESCE((status->>'generation')::bigint,0)::bigint AS reported
FROM backup_policies WHERE workspace_id = @workspace_id AND configuration->>'destinationId' = @destination_id::text
ORDER BY id FOR UPDATE;

-- name: AccountBackupStorageKeys :many
SELECT id,purpose,state,user_name,access_key_id,activated_at,revoked_at,holder_server_id
FROM backup_storage_keys WHERE workspace_id = @workspace_id AND account_id = @account_id;

-- name: DestinationBackupStorageKeys :many
-- The keys of a workspace's managed destinations, for their views: up to 20 for each, those not yet
-- revoked newest first, then the most recently revoked. Revoked keys are kept, so a destination
-- whose re-mint keeps failing gathers them, and a workspace has at most 100 destinations.
SELECT destination_id,id,purpose,state,user_name,holder_server_id,activated_at,revoked_at,attempts,last_error,handed_over
FROM (
    SELECT k.destination_id,k.id,k.purpose,k.state,k.user_name,k.holder_server_id,k.activated_at,k.revoked_at,k.attempts,k.last_error,k.created_at,
        (k.handed_over IS NOT NULL AND s.revoked AND k.handed_over = s.revocations)::bool AS handed_over,
        row_number() OVER (PARTITION BY k.destination_id ORDER BY k.state = 'revoked',CASE WHEN k.state = 'revoked' THEN k.revoked_at END DESC NULLS LAST,k.created_at DESC,k.id DESC) AS n
    FROM backup_storage_keys k JOIN servers s ON s.workspace_id = k.workspace_id AND s.id = k.holder_server_id
    WHERE k.workspace_id = @workspace_id AND k.destination_id IS NOT NULL
) ranked
WHERE n <= 20
ORDER BY destination_id,n LIMIT 2000;

-- name: UpdateBackupPolicyConfiguration :exec
-- A re-mint's generation bump. The policy keeps its sealed access.
UPDATE backup_policies SET configuration = @configuration WHERE workspace_id = @workspace_id AND id = @id;

-- name: ClaimDueKeyInstall :one
-- unscoped: the key sweep installs re-minted keys for every workspace. It claims one active
-- server key whose installs are due, moving its next look on first, so a pass that fails or runs
-- out of time on it keeps its place without trying it again at once. It reads whether a key lists
-- installs from lists_installs, through its index, and never the installs: which are waiting is
-- read in the key's own workspace (KeyPendingInstalls), under that workspace's share of the pass,
-- so a workspace's installs, however many an import gave it, cost only its share. It takes a key
-- of the workspace whose turn came longest ago, or that has had none, and records the turn, so
-- each workspace with installs due has a key claimed before any has a second, in a pass and
-- across passes: however many keys an import gave a workspace, another workspace waits only for
-- the workspaces ahead of it to have a turn each. Within a workspace, the key looked at longest
-- ago goes first.
WITH claimed AS (
    UPDATE backup_storage_keys SET install_next_at = clock_timestamp() + interval '1 minute'
    WHERE id = (SELECT k.id FROM backup_storage_keys k
        LEFT JOIN backup_key_install_turns t ON t.workspace_id = k.workspace_id
        WHERE k.purpose = 'server' AND k.state = 'active' AND k.lists_installs
            AND (k.install_next_at IS NULL OR k.install_next_at <= now())
            AND k.workspace_id <> ALL(@stalled_workspaces::uuid[])
        ORDER BY t.served_at NULLS FIRST,k.install_next_at NULLS FIRST,k.id
        LIMIT 1 FOR UPDATE OF k SKIP LOCKED)
    RETURNING workspace_id,id
), turn AS (
    INSERT INTO backup_key_install_turns(workspace_id,served_at) SELECT workspace_id,clock_timestamp() FROM claimed
    ON CONFLICT (workspace_id) DO UPDATE SET served_at = excluded.served_at
)
SELECT workspace_id,id FROM claimed;

-- name: KeyPendingInstalls :many
-- The policies in active environments whose install would carry the key and that their server
-- hasn't installed yet, still at the generation the re-mint wrote. A later owner's save installs
-- the key too, so it ends the wait. The generations are read from the key's installs, which
-- import checks, and a policy's own are compared with them as JSON rather than cast, a reported
-- one that isn't a number counting as none, so a malformed policy leaves only itself out or
-- pending.
SELECT k.install_attempts,p.id AS policy_id,p.environment_id,(i->>'generation')::bigint AS generation
FROM backup_storage_keys k
CROSS JOIN LATERAL jsonb_array_elements(k.installs) i
JOIN backup_policies p ON p.workspace_id = k.workspace_id AND p.id = (i->>'policy')::uuid AND p.configuration->'generation' = i->'generation'
JOIN environments e ON e.workspace_id = p.workspace_id AND e.id = p.environment_id AND e.state = 'active'
WHERE k.workspace_id = @workspace_id AND k.id = @id AND k.purpose = 'server' AND k.state = 'active'
    AND COALESCE(CASE WHEN jsonb_typeof(p.status->'generation') = 'number' THEN p.status->'generation' END,'0'::jsonb) < i->'generation'
ORDER BY p.id;

-- name: InstallOperationStates :many
SELECT request_key,state FROM execution_operations WHERE workspace_id = @workspace_id AND request_key = ANY(@request_keys::uuid[]);

-- name: RestKeyInstalls :exec
-- A key with no install waiting is looked at again in an hour rather than each pass. Its
-- installs stay listed, since supersession reads them, and a policy can come to wait on one
-- again, as when its server reports an older generation.
UPDATE backup_storage_keys SET install_next_at = clock_timestamp() + interval '1 hour'
WHERE workspace_id = @workspace_id AND id = @id;

-- name: RecordKeyInstallPass :exec
-- A key whose install ended without its server reporting it is tried again under a new request
-- key, backing off to an hour; one whose installs are queued or running is looked at again in a
-- minute.
UPDATE backup_storage_keys SET install_attempts = LEAST(install_attempts + CASE WHEN @retry::bool THEN 1 ELSE 0 END, 1000),
    install_next_at = clock_timestamp() + CASE WHEN @retry::bool
        THEN LEAST(interval '1 hour', interval '1 minute' * power(2, LEAST(install_attempts,10))) ELSE interval '1 minute' END
WHERE workspace_id = @workspace_id AND id = @id;

-- name: AlertingBackupStorageAccounts :many
-- The accounts whose latest check failed or found something the owner should look at, or whose
-- checks are deleting access keys, which may still work until a check confirms them gone.
-- A found user whose revocation keeps failing is still a user management didn't make, and a key
-- management holds whose revocation keeps failing may still work, as one whose user was moved off
-- the workspace's path does. A key whose mint never finished holds a secret nobody has.
SELECT a.id FROM backup_storage_accounts a
WHERE a.workspace_id = @workspace_id AND (a.check_error IS NOT NULL OR COALESCE((a.report->>'alert')::bool,false) OR cardinality(a.deleting_keys) > 0
    OR EXISTS(SELECT 1 FROM backup_storage_keys k WHERE k.workspace_id = a.workspace_id AND k.account_id = a.id
        AND k.state = 'revoking' AND k.attempts >= 3 AND (k.purpose = 'found' OR k.encrypted_secret IS NOT NULL)));

-- name: RelatchRevokedBackupStorageKey :execrows
-- A key recorded revoked whose user the account check still finds an hour later is revoked again.
-- Only the account's records say a user is gone; IAM is the source of truth for whether it is.
UPDATE backup_storage_keys SET state='revoking',revoked_at=NULL,next_attempt_at=clock_timestamp()
WHERE workspace_id = @workspace_id AND id = @id AND state = 'revoked';

-- name: WorkspaceServerStates :many
SELECT id,revoked FROM servers WHERE workspace_id = @workspace_id;

-- name: LatchRevokedHolderBackupStorageKeys :execrows
-- An imported workspace's active keys whose holder the archive records revoked, other than those
-- handed over at that revocation, are revoked by the importer too.
UPDATE backup_storage_keys k SET state='revoking',next_attempt_at=clock_timestamp()
FROM servers s
WHERE k.workspace_id = @workspace_id AND k.state = 'active' AND s.workspace_id = k.workspace_id AND s.id = k.holder_server_id
    AND s.revoked AND (k.handed_over IS NULL OR k.handed_over <> s.revocations);

-- name: FoundBackupStorageAcknowledgements :many
-- When the newest acknowledgement covering each user the accounts' latest checks found was made,
-- by the same rule as UnacknowledgedPeerBackupStorageUsers. Users not covered aren't listed. An
-- account's check reports at most 1000 users, and a workspace has at most 10 accounts.
SELECT a.id AS account_id, (u.value->>'id')::uuid AS identity, max(k.acknowledged_at)::timestamptz AS acknowledged_at
FROM backup_storage_accounts a
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(a.report->'found') = 'array' THEN a.report->'found' ELSE '[]'::jsonb END) AS u(value)
JOIN backup_storage_acknowledgements k ON k.workspace_id = a.workspace_id AND k.account_id = a.id AND k.identity = (u.value->>'id')::uuid
    AND ARRAY(SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(u.value->'accessKeyIds') = 'array' THEN u.value->'accessKeyIds' ELSE '[]'::jsonb END)) <@ k.access_key_ids
WHERE a.workspace_id = @workspace_id
GROUP BY 1,2 ORDER BY 1,2 LIMIT 10000;

-- name: AcknowledgeBackupStorageUser :exec
INSERT INTO backup_storage_acknowledgements(workspace_id,id,account_id,identity,user_name,iam_user_id,access_key_ids)
VALUES(@workspace_id,@id,@account_id,@identity,@user_name,@iam_user_id,@access_key_ids::text[]);

-- name: UnacknowledgedPeerBackupStorageUsers :many
-- The users each account's latest check found with its boundary and tagged with one of its peers,
-- as the account lists them now, that no acknowledgement covers. One covers a user when it has the
-- user's identity and holds every access key the check found on it. Management writes a peer's
-- tag as the UUID's canonical text, so a tag in any other form isn't a peer's.
SELECT (u.value->>'id')::uuid AS id FROM backup_storage_accounts a
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(a.report->'found') = 'array' THEN a.report->'found' ELSE '[]'::jsonb END) AS u(value)
WHERE a.workspace_id = @workspace_id AND u.value->>'bounded' = 'true' AND u.value->>'id' IS NOT NULL
    AND u.value->>'installationId' = ANY(a.peers::text[])
    AND NOT EXISTS(SELECT 1 FROM backup_storage_acknowledgements k
        WHERE k.workspace_id = a.workspace_id AND k.account_id = a.id AND k.identity = (u.value->>'id')::uuid
            AND ARRAY(SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(u.value->'accessKeyIds') = 'array' THEN u.value->'accessKeyIds' ELSE '[]'::jsonb END)) <@ k.access_key_ids)
ORDER BY 1 LIMIT 10000;
