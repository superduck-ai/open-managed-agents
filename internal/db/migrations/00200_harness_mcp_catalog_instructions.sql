-- +goose Up
ALTER TABLE harness_mcp_catalogs
    ADD COLUMN instructions text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE harness_mcp_catalogs
    DROP COLUMN IF EXISTS instructions;
