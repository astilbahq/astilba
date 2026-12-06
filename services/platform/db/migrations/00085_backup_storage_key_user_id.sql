-- +goose Up
-- The IAM user ID of the user a key's row names, as management learned it with proof: from the
-- mint that made the user, from the account check's listing of a found user, or from a check that
-- found the row's own access key on the user. IAM gives each user it creates a new ID, so a user
-- made again under a row's name, as someone holding the admin key can, has another, and the check
-- reports it rather than taking it for management's. NULL until management has learned it. See
-- internal/execution/backup_account_check.go.
--
-- It has no CHECK, which a column added to an existing table can't have and stay additive: only
-- AWS's answers and archives import checks (checkKeyUserID) write it.
--
-- Additive: the previous release neither reads nor writes either column. Rows it mints or finds have none,
-- which the account check backfills for a key it finds on its user, and a revoked one without it
-- counts as made again only once revoked an hour, when that release revoked it again anyway.
ALTER TABLE backup_storage_keys ADD COLUMN iam_user_id text;

-- reported_keys are the extra access keys, user/id, that the account's latest checks reported
-- deleted, newest first, up to 500. A revocation counts the keys it lists on its user before
-- deleting them, and a check may delete one of them and report it in between, or IAM may still
-- list one a check already reported: neither counts it again, since IAM never gives an access key
-- id to another key, so each is reported once. Like deleting_keys, it isn't in an archive.
ALTER TABLE backup_storage_accounts ADD COLUMN reported_keys text[] NOT NULL DEFAULT '{}';

INSERT INTO schema_additive_migrations (version) VALUES (85);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 85;
ALTER TABLE backup_storage_accounts DROP COLUMN reported_keys;
ALTER TABLE backup_storage_keys DROP COLUMN iam_user_id;
