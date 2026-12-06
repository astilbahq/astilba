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
-- Additive: the previous release neither reads nor writes it. Rows it mints or finds have none,
-- which the account check backfills for a key it finds on its user, and a revoked one without it
-- counts as made again only once revoked an hour, when that release revoked it again anyway.
ALTER TABLE backup_storage_keys ADD COLUMN iam_user_id text;

INSERT INTO schema_additive_migrations (version) VALUES (85);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 85;
ALTER TABLE backup_storage_keys DROP COLUMN iam_user_id;
