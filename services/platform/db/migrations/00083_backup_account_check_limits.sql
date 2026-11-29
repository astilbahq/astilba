-- +goose Up
-- When the account check last claimed one of a workspace's accounts. A claim takes the workspace
-- that has waited longest, so each workspace with a check due has one before any has a second,
-- across passes as well as within one: a workspace that keeps asking for checks of accounts it
-- has made slow to check delays another's by at most one check. This is the check's bookkeeping,
-- which no archive carries, so an import can't set it.
CREATE TABLE backup_account_check_turns (
 workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 served_at timestamptz NOT NULL
);

-- deleting_keys are the extra access keys checks have set out to delete that no check has yet
-- confirmed gone, each as its user's name and its id, user/id (an IAM user name has no slash). A
-- check adds a key before deleting it, so a deletion it then can't confirm, because it failed or
-- was overtaken, stays shown until a later check confirms the key gone and reports it; a key is
-- added once, however many checks try. check_failures counts the checks in a row that failed in
-- management, or at AWS while keys were being deleted, which space out their retries. Neither is
-- in an archive.
ALTER TABLE backup_storage_accounts ADD COLUMN deleting_keys text[] NOT NULL DEFAULT '{}';
ALTER TABLE backup_storage_accounts ADD COLUMN check_failures integer NOT NULL DEFAULT 0;

-- lapses_at is when the account's latest claim lapses unless its check reports or gives it back
-- first, and NULL once it has. With the index on checked_at, which finds the accounts asked for
-- (NULL) or due, the check claims every minute without reading the accounts that are neither.
ALTER TABLE backup_storage_accounts ADD COLUMN lapses_at timestamptz;
CREATE INDEX backup_storage_accounts_check_due ON backup_storage_accounts(checked_at);
CREATE INDEX backup_storage_accounts_check_lapse ON backup_storage_accounts(lapses_at);

-- Additive: the previous release neither reads nor writes the table or the columns. Deletions it
-- makes are reported in its own report, as before, and its claims ignore the turns. A claim it
-- made has no lapses_at; the account check gives each such claim the previous release's lease
-- when management starts, so one whose check died lapses as it did there.
INSERT INTO schema_additive_migrations (version) VALUES (83);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 83;
DROP INDEX backup_storage_accounts_check_lapse;
DROP INDEX backup_storage_accounts_check_due;
ALTER TABLE backup_storage_accounts DROP COLUMN deleting_keys, DROP COLUMN check_failures, DROP COLUMN lapses_at;
DROP TABLE backup_account_check_turns;
