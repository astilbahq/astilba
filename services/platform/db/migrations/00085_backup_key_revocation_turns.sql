-- +goose Up
-- astilba: not additive: it adds triggers and a check to backup_storage_keys, which an older release writes, moves the next attempt of keys still waiting on their mint, and drops the index an older release's revocation claim reads.
-- The key sweep revokes latched keys a workspace's turn at a time, so a claim reads one turn and
-- one key, however many keys any workspace has due, and a workspace with many keys due waits
-- behind every other workspace waiting before it has a second key claimed.

-- The rows are put right before the triggers that keep them so exist, so no key may be written
-- between the two, as one could be if an older release were still running.
LOCK TABLE backup_storage_keys IN SHARE ROW EXCLUSIVE MODE;

-- A mint's deadline is minutes after its key's row is made; only an archive could carry one past
-- the year 9999. Adding to one near the largest timestamp fails, and a statement that latches keys
-- across workspaces would then fail for all of them, so no deadline may be that late.
UPDATE backup_storage_keys SET mint_deadline = '9999-12-31T00:00:00Z' WHERE mint_deadline >= '10000-01-01T00:00:00Z';
ALTER TABLE backup_storage_keys ADD CONSTRAINT backup_storage_keys_mint_deadline_bounded CHECK(mint_deadline < '10000-01-01T00:00:00Z');

-- A key that never activated may still have a create call in flight until five minutes past its
-- mint deadline, so it can't be revoked before then. Its next attempt is never earlier, so when a
-- workspace's next key is due is its earliest next attempt, read from one index entry, rather than
-- found by passing over keys still waiting on their mint, which an import can bring in any number.
UPDATE backup_storage_keys SET next_attempt_at = mint_deadline + interval '5 minutes'
WHERE state = 'revoking' AND activated_at IS NULL AND purpose <> 'found' AND next_attempt_at < mint_deadline + interval '5 minutes';
-- +goose StatementBegin
CREATE FUNCTION backup_key_revocation_not_before() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.next_attempt_at := GREATEST(NEW.next_attempt_at,NEW.mint_deadline + interval '5 minutes');
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_key_revocation_not_before BEFORE INSERT OR UPDATE OF state,next_attempt_at,mint_deadline,activated_at,purpose ON backup_storage_keys
FOR EACH ROW WHEN (NEW.state = 'revoking' AND NEW.activated_at IS NULL AND NEW.purpose <> 'found') EXECUTE FUNCTION backup_key_revocation_not_before();

-- A workspace's revoking keys in the order the claim takes them. It replaces the index over every
-- workspace's revoking keys, which a claim no longer reads.
CREATE INDEX backup_storage_keys_workspace_revocation_due ON backup_storage_keys(workspace_id,next_attempt_at,id) WHERE state = 'revoking';
DROP INDEX backup_storage_keys_due;

-- A revocation claim takes the workspace whose turn is readiest: ready_at is when the workspace
-- next has a key due, but never before its last turn, so a workspace just served goes behind every
-- workspace already waiting. A workspace with no key revoking waits at infinity until one is. Like
-- the install and re-mint turns, this is the sweep's bookkeeping, which no archive carries, so an
-- import can't set it. Every workspace with a key has a turn, made with its first key, so a write
-- that latches keys outside its workspace's write turn, as the sweep's latches do, can take the
-- turns it will bring forward before it takes any key.
CREATE TABLE backup_key_revocation_turns (
 workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 ready_at timestamptz NOT NULL
);
CREATE INDEX backup_key_revocation_turns_ready ON backup_key_revocation_turns(ready_at,workspace_id);
INSERT INTO backup_key_revocation_turns(workspace_id,ready_at)
SELECT k.workspace_id,GREATEST(COALESCE(min(k.next_attempt_at) FILTER (WHERE k.state = 'revoking'),'infinity'::timestamptz),clock_timestamp())
FROM backup_storage_keys k GROUP BY k.workspace_id;

-- +goose StatementBegin
CREATE FUNCTION backup_key_revocation_turn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO backup_key_revocation_turns(workspace_id,ready_at)
    SELECT DISTINCT n.workspace_id,'infinity'::timestamptz FROM new_keys n
    WHERE NOT EXISTS(SELECT FROM backup_key_revocation_turns t WHERE t.workspace_id = n.workspace_id)
    ORDER BY n.workspace_id
    ON CONFLICT (workspace_id) DO NOTHING;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER backup_key_revocation_turn AFTER INSERT ON backup_storage_keys REFERENCING NEW TABLE AS new_keys
FOR EACH STATEMENT EXECUTE FUNCTION backup_key_revocation_turn();

-- Every write that brings a key due, whichever path makes it (a latch, a retry, an import, a found
-- user, a recovery's merge), brings its workspace's turn forward to then, or to now if that has
-- passed, so a key due in the past, as an import may write, can't put its workspace ahead of those
-- already waiting. It does so as the write commits, so the turn is the last row a write locks: a
-- write never holds the turn while it waits on a key, and a claim holding the turn makes it wait
-- only for the claim, whose look the write's key, not yet committed, isn't in. The key is read
-- again then, so a key revoked or deleted later in the transaction brings nothing forward.
-- +goose StatementBegin
CREATE FUNCTION backup_key_revocation_due() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    due timestamptz;
BEGIN
    SELECT k.next_attempt_at INTO due FROM backup_storage_keys k WHERE k.id = NEW.id AND k.state = 'revoking';
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    INSERT INTO backup_key_revocation_turns(workspace_id,ready_at) VALUES (NEW.workspace_id,GREATEST(due,clock_timestamp()))
    ON CONFLICT (workspace_id) DO UPDATE SET ready_at = excluded.ready_at WHERE backup_key_revocation_turns.ready_at > excluded.ready_at;
    RETURN NULL;
END
$$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER backup_key_revocation_latched AFTER INSERT ON backup_storage_keys DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.state = 'revoking') EXECUTE FUNCTION backup_key_revocation_due();
CREATE CONSTRAINT TRIGGER backup_key_revocation_brought_due AFTER UPDATE OF state,next_attempt_at ON backup_storage_keys DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.state = 'revoking' AND (OLD.state <> 'revoking' OR NEW.next_attempt_at < OLD.next_attempt_at)) EXECUTE FUNCTION backup_key_revocation_due();

-- +goose Down
DROP TRIGGER backup_key_revocation_brought_due ON backup_storage_keys;
DROP TRIGGER backup_key_revocation_latched ON backup_storage_keys;
DROP FUNCTION backup_key_revocation_due();
DROP TRIGGER backup_key_revocation_turn ON backup_storage_keys;
DROP FUNCTION backup_key_revocation_turn();
DROP TABLE backup_key_revocation_turns;
CREATE INDEX backup_storage_keys_due ON backup_storage_keys(next_attempt_at) WHERE state = 'revoking';
DROP INDEX backup_storage_keys_workspace_revocation_due;
DROP TRIGGER backup_key_revocation_not_before ON backup_storage_keys;
DROP FUNCTION backup_key_revocation_not_before();
ALTER TABLE backup_storage_keys DROP CONSTRAINT backup_storage_keys_mint_deadline_bounded;
