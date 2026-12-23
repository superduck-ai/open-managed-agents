-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN lease_worker_id text,
    ADD COLUMN lease_claimed_at timestamptz;

CREATE INDEX idx_harness_thread_state_running_redis_lease
    ON harness_thread_state (lease_claimed_at)
    WHERE (execution->>'state') = 'running' AND lease_token_hash IS NOT NULL AND lease_expires_at IS NULL;

DROP INDEX IF EXISTS harness_thread_wake_pending_idx;

-- +goose Down
CREATE INDEX IF NOT EXISTS harness_thread_wake_pending_idx
    ON harness_thread_state (id)
    WHERE execution->>'wake_pending' = 'true';

DROP INDEX IF EXISTS idx_harness_thread_state_running_redis_lease;

ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS lease_claimed_at,
    DROP COLUMN IF EXISTS lease_worker_id;
