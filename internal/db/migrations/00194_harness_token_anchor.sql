-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN token_anchor jsonb NOT NULL DEFAULT '{}'::jsonb;

-- +goose Down
ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS token_anchor;
