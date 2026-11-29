-- +goose Up
-- astilba: not additive: it adds a generated column, which the additive check can't verify. Its expression can't fail, so an older release's writes go through, and that release never reads it or the new table.
-- Which keys the key sweep may claim for installs, kept out of the installs themselves. A claim
-- that read each active server key's installs, up to 64 KB apiece, would cost every workspace's
-- pass in proportion to all the installs any import listed, parked keys' included. The index
-- holds only the keys listing any, so a claim reads the due ones' entries and rows, never their
-- installs.
ALTER TABLE backup_storage_keys ADD COLUMN lists_installs boolean GENERATED ALWAYS AS (installs <> '[]'::jsonb) STORED;
CREATE INDEX backup_storage_keys_install_due ON backup_storage_keys(install_next_at) WHERE purpose = 'server' AND state = 'active' AND lists_installs;

-- When the key sweep last claimed one of a workspace's keys for installs. A claim takes the
-- workspace that has waited longest, so each workspace with installs due has a turn before any
-- has a second, across passes as well as within one. A key's own install_next_at and id can't
-- order workspaces, since an import writes both. This is the sweep's bookkeeping, which no archive
-- carries, so an import can't set it.
CREATE TABLE backup_key_install_turns (
 workspace_id uuid PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
 served_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE backup_key_install_turns;
DROP INDEX backup_storage_keys_install_due;
ALTER TABLE backup_storage_keys DROP COLUMN lists_installs;
