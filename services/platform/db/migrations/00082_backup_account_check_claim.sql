-- +goose Up
-- Counts the claims of a backup storage account's check, and names the claim that last reported.
-- Each claim takes the next check_claim. A check records, or gives its claim back, only while the
-- account's check_claim is still its own, so a check overtaken by a later claim records nothing,
-- whatever requests, reports and releases came in between. A report or failure sets
-- reported_claim to its claim, so a claim is unreported while reported_claim is behind it. Neither
-- compares times taken in different transactions, which a clock that steps back would reorder.
-- See internal/execution/backup_account_check.go.
--
-- Additive: the previous release neither reads nor writes them. A claim it made, before or while
-- this one runs, reads to this one as reported, so one whose check died is due again a day after
-- it, as in the previous release.
ALTER TABLE backup_storage_accounts ADD COLUMN check_claim bigint NOT NULL DEFAULT 0;
ALTER TABLE backup_storage_accounts ADD COLUMN reported_claim bigint NOT NULL DEFAULT 0;

INSERT INTO schema_additive_migrations (version) VALUES (82);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 82;
ALTER TABLE backup_storage_accounts DROP COLUMN check_claim, DROP COLUMN reported_claim;
