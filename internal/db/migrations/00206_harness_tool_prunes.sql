-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN tool_prunes jsonb NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS tool_prunes;
