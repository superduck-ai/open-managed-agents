-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS code_sessions_claim_queue_v2_idx
    ON code_sessions (worker_claim_requested_at ASC, uuid ASC)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND worker_claim_requested_at IS NOT NULL
      AND metadata #>> '{config,worker_transport}' = 'claim';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_queue_v2_idx;
