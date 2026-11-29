-- +goose Up
-- astilba: not additive: it adds a trigger to backup_storage_keys, which an older release writes, and renames the column of backup_key_install_turns that an older release's install claim writes.
-- The key sweep's reads of managed keys, each bounded however many keys an import gave a workspace.

-- A destination's newest active server key, which supersession and the destination's current key
-- read, is one probe rather than a sort of the destination's keys.
CREATE INDEX backup_storage_keys_active_server ON backup_storage_keys(workspace_id,destination_id,activated_at DESC,id DESC) WHERE purpose = 'server' AND state = 'active';
-- Keys still minting, which the sweep latches once their deadline passes, are found without
-- reading every key ever made: revoked keys are kept.
CREATE INDEX backup_storage_keys_minting ON backup_storage_keys(mint_deadline) WHERE state = 'minting';
-- A workspace's oldest due install, which an install claim takes once the workspace's turn has
-- come. It replaces the index over every workspace's due installs, which a claim no longer reads.
CREATE INDEX backup_storage_keys_workspace_install_due ON backup_storage_keys(workspace_id,install_next_at NULLS FIRST,id) WHERE purpose = 'server' AND state = 'active' AND lists_installs;
DROP INDEX backup_storage_keys_install_due;

-- An install claim takes the workspace whose turn is readiest: ready_at is when the workspace next
-- has a key's installs due, but never before its last turn. So a claim reads a turn and a key,
-- however many keys any workspace has due, and a workspace just served goes behind every workspace
-- already waiting. A workspace with no key listing installs waits at infinity until one does.
ALTER TABLE backup_key_install_turns RENAME COLUMN served_at TO ready_at;
UPDATE backup_key_install_turns t SET ready_at = GREATEST(t.ready_at, COALESCE((SELECT min(COALESCE(k.install_next_at,'-infinity'::timestamptz)) FROM backup_storage_keys k
    WHERE k.workspace_id = t.workspace_id AND k.purpose = 'server' AND k.state = 'active' AND k.lists_installs),'infinity'::timestamptz));
INSERT INTO backup_key_install_turns(workspace_id,ready_at)
SELECT k.workspace_id,GREATEST(min(COALESCE(k.install_next_at,'-infinity'::timestamptz)),clock_timestamp()) FROM backup_storage_keys k
WHERE k.purpose = 'server' AND k.state = 'active' AND k.lists_installs
GROUP BY k.workspace_id
ON CONFLICT (workspace_id) DO NOTHING;
CREATE INDEX backup_key_install_turns_ready ON backup_key_install_turns(ready_at,workspace_id);

-- Every write that can bring a key's installs due, whichever path makes it (activation, import,
-- a recovery's merge), brings its workspace's turn forward to then, or to now if that has passed,
-- so a key due in the past, as an import may write, can't put its workspace ahead of those already
-- waiting.
-- +goose StatementBegin
CREATE FUNCTION backup_key_install_ready() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO backup_key_install_turns(workspace_id,ready_at)
    VALUES (NEW.workspace_id,GREATEST(COALESCE(NEW.install_next_at,'-infinity'::timestamptz),clock_timestamp()))
    ON CONFLICT (workspace_id) DO UPDATE SET ready_at = LEAST(backup_key_install_turns.ready_at,excluded.ready_at);
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_key_install_ready AFTER INSERT OR UPDATE OF state,installs,install_next_at ON backup_storage_keys
FOR EACH ROW WHEN (NEW.purpose = 'server' AND NEW.state = 'active' AND NEW.lists_installs) EXECUTE FUNCTION backup_key_install_ready();

-- When the key sweep last latched a workspace's superseded keys, and the last destination it
-- finished with. The sweep takes the workspace that has waited longest, so however many
-- destinations an import gave a workspace, each other workspace waits only for those ahead of it
-- to have a turn each, and a workspace's next turn goes on after that destination. Like the install
-- turns, this is the sweep's bookkeeping, which no archive carries.
CREATE TABLE backup_key_latch_turns (
 workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 served_at timestamptz NOT NULL,
 last_destination uuid
);

-- +goose Down
DROP TABLE backup_key_latch_turns;
DROP TRIGGER backup_key_install_ready ON backup_storage_keys;
DROP FUNCTION backup_key_install_ready();
DROP INDEX backup_key_install_turns_ready;
ALTER TABLE backup_key_install_turns RENAME COLUMN ready_at TO served_at;
CREATE INDEX backup_storage_keys_install_due ON backup_storage_keys(install_next_at) WHERE purpose = 'server' AND state = 'active' AND lists_installs;
DROP INDEX backup_storage_keys_workspace_install_due;
DROP INDEX backup_storage_keys_minting;
DROP INDEX backup_storage_keys_active_server;
