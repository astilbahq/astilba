-- +goose Up
-- astilba: not additive: it adds a generated column, which the additive check can't verify. Its expression can't fail, so an older release's writes go through, and that release never reads it.
-- Which keys the key sweep may claim for installs, kept out of the installs themselves. A claim
-- that read each active server key's installs, up to 64 KB apiece, would cost every workspace's
-- pass in proportion to all the installs any import listed, parked keys' included. The index
-- holds only the keys listing any, so a claim reads the due ones' entries and rows, never their
-- installs.
ALTER TABLE backup_storage_keys ADD COLUMN lists_installs boolean GENERATED ALWAYS AS (installs <> '[]'::jsonb) STORED;
CREATE INDEX backup_storage_keys_install_due ON backup_storage_keys(install_next_at) WHERE purpose = 'server' AND state = 'active' AND lists_installs;

-- +goose Down
DROP INDEX backup_storage_keys_install_due;
ALTER TABLE backup_storage_keys DROP COLUMN lists_installs;
