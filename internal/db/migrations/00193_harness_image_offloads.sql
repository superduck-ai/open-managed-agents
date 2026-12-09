-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN image_offloads jsonb NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS image_offloads;
