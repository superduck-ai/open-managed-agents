-- +goose Up
ALTER TABLE harness_thread_state ADD COLUMN recovery_check_at timestamptz;

CREATE INDEX idx_harness_pending_recovery
    ON harness_thread_state (recovery_check_at NULLS FIRST, session_uuid, thread_uuid)
    WHERE execution_state = 'pending' AND execution_input_uuid IS NOT NULL;

-- +goose Down
DROP INDEX idx_harness_pending_recovery;
ALTER TABLE harness_thread_state DROP COLUMN recovery_check_at;
