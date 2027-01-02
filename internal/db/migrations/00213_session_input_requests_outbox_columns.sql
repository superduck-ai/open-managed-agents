-- +goose Up
ALTER TABLE session_input_requests
    ADD COLUMN IF NOT EXISTS next_attempt_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN IF NOT EXISTS attempt_count integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS claimed_until timestamptz;

-- +goose Down
ALTER TABLE session_input_requests
    DROP COLUMN IF EXISTS claimed_until,
    DROP COLUMN IF EXISTS attempt_count,
    DROP COLUMN IF EXISTS next_attempt_at;
