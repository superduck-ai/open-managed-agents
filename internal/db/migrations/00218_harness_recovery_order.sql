-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_token_recovery_order
    ON harness_llm_attempts(workspace_uuid, session_uuid, settlement_due, uuid)
    WHERE settlement_due IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS harness_token_recovery_due;
DROP INDEX CONCURRENTLY IF EXISTS harness_token_recovery_session;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_token_recovery_session
    ON harness_llm_attempts(workspace_uuid, session_uuid, settlement_due)
    WHERE settlement_due IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_token_recovery_due
    ON harness_llm_attempts(settlement_due, uuid)
    WHERE settlement_due IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS harness_token_recovery_order;
