-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS code_sessions_claim_reaper_v1_idx
    ON code_sessions (worker_lease_expires_at ASC NULLS FIRST, uuid ASC)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND worker_claim_requested_at IS NULL
      AND worker_status IN ('running', 'requires_action')
      AND metadata #>> '{config,worker_transport}' = 'claim';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_reaper_v1_idx;
