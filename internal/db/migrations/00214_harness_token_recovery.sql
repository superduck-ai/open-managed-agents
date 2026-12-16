-- +goose Up
ALTER TABLE harness_llm_attempts
    ADD COLUMN recoverable boolean NOT NULL DEFAULT false,
    ADD COLUMN settlement_due timestamptz,
    ADD COLUMN settlement_event_id text;
CREATE INDEX harness_token_recovery_due ON harness_llm_attempts(settlement_due,uuid)
    WHERE settlement_due IS NOT NULL;
CREATE INDEX harness_token_recovery_session ON harness_llm_attempts(workspace_uuid,session_uuid,settlement_due)
    WHERE settlement_due IS NOT NULL;
CREATE UNIQUE INDEX harness_token_event_once ON harness_llm_attempts(workspace_uuid,settlement_event_id)
    WHERE settlement_event_id IS NOT NULL;

-- +goose Down
ALTER TABLE harness_llm_attempts DROP COLUMN settlement_event_id, DROP COLUMN settlement_due, DROP COLUMN recoverable;
