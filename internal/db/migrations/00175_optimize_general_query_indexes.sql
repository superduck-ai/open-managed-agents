-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_worker_claim_requested_v1_idx;
CREATE INDEX CONCURRENTLY code_sessions_worker_claim_requested_v1_idx
    ON code_sessions (worker_claim_requested_at, uuid)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND (metadata #>> '{config,worker_transport}') = 'claim'
      AND worker_claim_requested_at IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS sessions_claim_live_status_v1_idx;
CREATE INDEX CONCURRENTLY sessions_claim_live_status_v1_idx
    ON sessions (workspace_uuid, uuid, organization_uuid)
    WHERE deleted_at IS NULL
      AND status IN ('running', 'rescheduling');

DROP INDEX CONCURRENTLY IF EXISTS environment_work_queued_claim_v1_idx;
CREATE INDEX CONCURRENTLY environment_work_queued_claim_v1_idx
    ON environment_work (created_at, uuid)
    WHERE deleted_at IS NULL
      AND state = 'queued';

DROP INDEX CONCURRENTLY IF EXISTS environments_self_hosted_v1_idx;
CREATE INDEX CONCURRENTLY environments_self_hosted_v1_idx
    ON environments (workspace_uuid, uuid, organization_uuid)
    WHERE (config ->> 'type') = 'self_hosted';

DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_result_object_key_v1_idx;
CREATE INDEX CONCURRENTLY sandbox_tool_calls_result_object_key_v1_idx
    ON sandbox_tool_calls (workspace_uuid, result_object_key)
    WHERE result_object_key IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_late_result_object_key_v1_idx;
CREATE INDEX CONCURRENTLY sandbox_tool_calls_late_result_object_key_v1_idx
    ON sandbox_tool_calls (workspace_uuid, (late_result->>'object_key'))
    WHERE late_result->>'object_key' IS NOT NULL;

DROP INDEX CONCURRENTLY IF EXISTS session_events_model_request_end_backfill_v1_idx;
CREATE INDEX CONCURRENTLY session_events_model_request_end_backfill_v1_idx
    ON session_events (created_at, uuid)
    WHERE deleted_at IS NULL
      AND event_type = 'span.model_request_end';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS session_events_model_request_end_backfill_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_late_result_object_key_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS sandbox_tool_calls_result_object_key_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS environments_self_hosted_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS environment_work_queued_claim_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS sessions_claim_live_status_v1_idx;
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_worker_claim_requested_v1_idx;
