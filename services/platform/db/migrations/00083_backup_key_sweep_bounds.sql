-- +goose Up
-- astilba: not additive: it adds triggers to backup_storage_keys, backup_destinations, servers and backup_storage_accounts, which an older release writes, and renames the column of backup_key_install_turns that an older release's install claim writes.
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

-- A re-mint claim takes the workspace whose turn is readiest and looks at that workspace's
-- destination woken longest ago, so it reads a turn, a wake and a few index probes of the
-- destination's keys, however many destinations and keys any workspace has. A look that finds the
-- destination needs no key parks it until it could next need one by time alone (its newest key's
-- rotation, or the end of a back-off); anything else that can make it need one wakes it. Whether
-- a destination has a key minting, or ever had one activated, is found without reading every key
-- it ever had.
CREATE INDEX backup_storage_keys_destination_minting ON backup_storage_keys(workspace_id,destination_id) WHERE state = 'minting';
CREATE INDEX backup_storage_keys_destination_activated ON backup_storage_keys(workspace_id,destination_id) WHERE purpose = 'server' AND activated_at IS NOT NULL;
CREATE TABLE backup_remint_turns (
 workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 ready_at timestamptz NOT NULL
);
CREATE INDEX backup_remint_turns_ready ON backup_remint_turns(ready_at,workspace_id);
-- A write that wakes a destination only inserts its wake, so it never waits on another's, and the
-- look that answers a destination's wakes deletes them. A wake doesn't hold its destination, which
-- may be deleted in the statement that woke it, as a placeholder is with its keys: the look answers
-- the wake of one that has gone.
CREATE TABLE backup_remint_wakes (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
 destination_id uuid NOT NULL, wake_at timestamptz NOT NULL
);
CREATE INDEX backup_remint_wakes_due ON backup_remint_wakes(workspace_id,wake_at);
CREATE INDEX backup_remint_wakes_destination ON backup_remint_wakes(workspace_id,destination_id);
INSERT INTO backup_remint_wakes(workspace_id,destination_id,wake_at)
SELECT workspace_id,id,clock_timestamp() FROM backup_destinations WHERE account_id IS NOT NULL;
INSERT INTO backup_remint_turns(workspace_id,ready_at)
SELECT DISTINCT workspace_id,clock_timestamp() FROM backup_destinations WHERE account_id IS NOT NULL;

-- Wakes managed destinations at wake_at. As the writing transaction commits, each wake brings its
-- workspace's turn forward to then, or to now if that has passed, and a destination keeps only its
-- earliest wake, so however often its writes wake it, a look answers one. The turn is the last row
-- a write locks, so a write, even one outside its workspace's write turn such as the sweep's latch
-- of every workspace's expired mints, never holds the turn while it waits on another row, nor
-- waits on a turn while it holds a row another write wants. A claim holding the turn makes the
-- write wait only for the claim; the write's wake, not yet committed, is outside the claim's look
-- and keeps the destination woken. Writes settle a workspace's wakes one at a time, in its turn,
-- and wakes are inserted, and so turns taken, in workspace order.
-- +goose StatementBegin
CREATE FUNCTION backup_remint_wake(workspaces uuid[],destinations uuid[],wake_at timestamptz) RETURNS void LANGUAGE sql AS $$
    INSERT INTO backup_remint_wakes(workspace_id,destination_id,wake_at)
    SELECT w,d,wake_at FROM unnest(workspaces,destinations) AS u(w,d)
    WHERE EXISTS(SELECT FROM backup_destinations x WHERE x.workspace_id = w AND x.id = d AND x.account_id IS NOT NULL)
    ORDER BY w,d;
$$;
CREATE FUNCTION backup_remint_woken() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS(SELECT FROM backup_remint_wakes w WHERE w.id = NEW.id) THEN
        RETURN NULL; -- an earlier wake of the same destination in this transaction answered it
    END IF;
    INSERT INTO backup_remint_turns(workspace_id,ready_at) VALUES (NEW.workspace_id,GREATEST(NEW.wake_at,clock_timestamp()))
    ON CONFLICT (workspace_id) DO UPDATE SET ready_at = excluded.ready_at WHERE backup_remint_turns.ready_at > excluded.ready_at;
    DELETE FROM backup_remint_wakes w
    WHERE w.workspace_id = NEW.workspace_id AND w.destination_id = NEW.destination_id AND (w.wake_at,w.id) > (NEW.wake_at,NEW.id);
    DELETE FROM backup_remint_wakes w
    WHERE w.id = NEW.id AND EXISTS(SELECT FROM backup_remint_wakes o
        WHERE o.workspace_id = NEW.workspace_id AND o.destination_id = NEW.destination_id AND o.id <> NEW.id);
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER backup_remint_woken AFTER INSERT ON backup_remint_wakes DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION backup_remint_woken();

-- A server key's destination wakes whenever the key is made, changes state or activates, or is
-- deleted: whether it has a key active, a mint under way, or ever had one is read from them.
-- +goose StatementBegin
CREATE FUNCTION backup_remint_key_wake() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    ws uuid[];
    ds uuid[];
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT array_agg(workspace_id ORDER BY workspace_id,destination_id),array_agg(destination_id ORDER BY workspace_id,destination_id) INTO ws,ds
        FROM (SELECT DISTINCT n.workspace_id,n.destination_id FROM new_keys n WHERE n.purpose = 'server' AND n.destination_id IS NOT NULL) k;
    ELSIF TG_OP = 'UPDATE' THEN
        SELECT array_agg(workspace_id ORDER BY workspace_id,destination_id),array_agg(destination_id ORDER BY workspace_id,destination_id) INTO ws,ds
        FROM (SELECT DISTINCT n.workspace_id,n.destination_id FROM new_keys n JOIN old_keys o ON o.id = n.id
            WHERE n.purpose = 'server' AND n.destination_id IS NOT NULL
                AND (o.state IS DISTINCT FROM n.state OR o.activated_at IS DISTINCT FROM n.activated_at OR o.destination_id IS DISTINCT FROM n.destination_id)) k;
    ELSE
        SELECT array_agg(workspace_id ORDER BY workspace_id,destination_id),array_agg(destination_id ORDER BY workspace_id,destination_id) INTO ws,ds
        FROM (SELECT DISTINCT o.workspace_id,o.destination_id FROM old_keys o WHERE o.purpose = 'server' AND o.destination_id IS NOT NULL) k;
    END IF;
    IF ws IS NOT NULL THEN
        PERFORM backup_remint_wake(ws,ds,clock_timestamp());
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_remint_key_inserted AFTER INSERT ON backup_storage_keys REFERENCING NEW TABLE AS new_keys
FOR EACH STATEMENT EXECUTE FUNCTION backup_remint_key_wake();
CREATE TRIGGER backup_remint_key_updated AFTER UPDATE ON backup_storage_keys REFERENCING OLD TABLE AS old_keys NEW TABLE AS new_keys
FOR EACH STATEMENT EXECUTE FUNCTION backup_remint_key_wake();
CREATE TRIGGER backup_remint_key_deleted AFTER DELETE ON backup_storage_keys REFERENCING OLD TABLE AS old_keys
FOR EACH STATEMENT EXECUTE FUNCTION backup_remint_key_wake();

-- A managed destination wakes when it is made, when its server or account changes, and when its
-- re-mint is asked for, retried, claimed, backs off or succeeds: at its next attempt, or now.
-- +goose StatementBegin
CREATE FUNCTION backup_remint_destination_wake() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM backup_remint_wake(ARRAY[NEW.workspace_id],ARRAY[NEW.id],GREATEST(COALESCE(NEW.remint_next_at,'-infinity'::timestamptz),clock_timestamp()));
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_remint_destination_changed AFTER INSERT OR UPDATE OF remint_next_at,rekey_requested_at,remint_error,server_id,account_id ON backup_destinations
FOR EACH ROW WHEN (NEW.account_id IS NOT NULL) EXECUTE FUNCTION backup_remint_destination_wake();

-- A server's managed destinations wake when it is revoked or renewed, and an account's when its
-- rotation period changes.
-- +goose StatementBegin
CREATE FUNCTION backup_remint_server_wake() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM backup_remint_wake(array_agg(d.workspace_id ORDER BY d.id),array_agg(d.id ORDER BY d.id),clock_timestamp())
    FROM backup_destinations d WHERE d.workspace_id = NEW.workspace_id AND d.server_id = NEW.id AND d.account_id IS NOT NULL
    HAVING count(*) > 0;
    RETURN NULL;
END
$$;
CREATE FUNCTION backup_remint_account_wake() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM backup_remint_wake(array_agg(d.workspace_id ORDER BY d.id),array_agg(d.id ORDER BY d.id),clock_timestamp())
    FROM backup_destinations d WHERE d.workspace_id = NEW.workspace_id AND d.account_id = NEW.id
    HAVING count(*) > 0;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_remint_server_changed AFTER UPDATE OF revoked ON servers
FOR EACH ROW WHEN (OLD.revoked IS DISTINCT FROM NEW.revoked) EXECUTE FUNCTION backup_remint_server_wake();
CREATE TRIGGER backup_remint_account_changed AFTER UPDATE OF key_rotation_days ON backup_storage_accounts
FOR EACH ROW WHEN (OLD.key_rotation_days IS DISTINCT FROM NEW.key_rotation_days) EXECUTE FUNCTION backup_remint_account_wake();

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
DROP TRIGGER backup_remint_account_changed ON backup_storage_accounts;
DROP TRIGGER backup_remint_server_changed ON servers;
DROP TRIGGER backup_remint_destination_changed ON backup_destinations;
DROP TRIGGER backup_remint_key_deleted ON backup_storage_keys;
DROP TRIGGER backup_remint_key_updated ON backup_storage_keys;
DROP TRIGGER backup_remint_key_inserted ON backup_storage_keys;
DROP FUNCTION backup_remint_account_wake();
DROP FUNCTION backup_remint_server_wake();
DROP FUNCTION backup_remint_destination_wake();
DROP FUNCTION backup_remint_key_wake();
DROP TRIGGER backup_remint_woken ON backup_remint_wakes;
DROP FUNCTION backup_remint_woken();
DROP FUNCTION backup_remint_wake(uuid[],uuid[],timestamptz);
DROP TABLE backup_remint_wakes;
DROP TABLE backup_remint_turns;
DROP INDEX backup_storage_keys_destination_activated;
DROP INDEX backup_storage_keys_destination_minting;
DROP TRIGGER backup_key_install_ready ON backup_storage_keys;
DROP FUNCTION backup_key_install_ready();
DROP INDEX backup_key_install_turns_ready;
ALTER TABLE backup_key_install_turns RENAME COLUMN ready_at TO served_at;
CREATE INDEX backup_storage_keys_install_due ON backup_storage_keys(install_next_at) WHERE purpose = 'server' AND state = 'active' AND lists_installs;
DROP INDEX backup_storage_keys_workspace_install_due;
DROP INDEX backup_storage_keys_minting;
DROP INDEX backup_storage_keys_active_server;
