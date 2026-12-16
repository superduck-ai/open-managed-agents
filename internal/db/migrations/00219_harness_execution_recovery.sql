-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN next_dispatch_at TIMESTAMPTZ,
    ADD COLUMN fallback_at TIMESTAMPTZ;

CREATE INDEX idx_harness_thread_state_running_lease
    ON harness_thread_state (lease_expires_at)
    WHERE (execution->>'state') = 'running' AND lease_expires_at IS NOT NULL;

CREATE INDEX idx_harness_thread_state_wake_pending
    ON harness_thread_state (fallback_at, next_dispatch_at, id)
    WHERE (execution->>'wake_pending') = 'true';

-- +goose Down
DROP INDEX IF EXISTS idx_harness_thread_state_wake_pending;
DROP INDEX IF EXISTS idx_harness_thread_state_running_lease;

ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS fallback_at,
    DROP COLUMN IF EXISTS next_dispatch_at;
