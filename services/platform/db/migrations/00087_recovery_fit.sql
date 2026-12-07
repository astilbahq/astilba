-- +goose Up
-- What a cross-host root's checkpoint passes measured of the recovery bases that didn't fit their
-- envelope: each such base's change count and envelope size, oldest first. A pass captures one base
-- at most, so a base that has to shorten its window takes one pass per seal, and each pass starts
-- from what the ones before it measured, even after the process that ran them has gone. The pass
-- that registers the root's base clears it. See internal/execution/recovery_checkpoints.go.
--
-- Additive: the previous release neither reads nor writes it, and captures its window afresh, as
-- before, for a root that carries one.
ALTER TABLE cross_host_operations ADD COLUMN recovery_fit jsonb;

INSERT INTO schema_additive_migrations (version) VALUES (87);

-- +goose Down
DELETE FROM schema_additive_migrations WHERE version = 87;
ALTER TABLE cross_host_operations DROP COLUMN recovery_fit;
