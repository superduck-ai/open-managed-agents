-- +goose Up
ALTER TABLE environment_sandboxes
    ADD COLUMN IF NOT EXISTS port_protected_until timestamptz;

-- +goose Down
ALTER TABLE environment_sandboxes
    DROP COLUMN IF EXISTS port_protected_until;
