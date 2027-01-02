-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS code_sessions_claim_queue_v2_idx
    ON code_sessions (worker_claim_requested_at ASC, uuid ASC)
    WHERE deleted_at IS NULL
      AND status = 'active'
      AND worker_claim_requested_at IS NOT NULL
      AND metadata #>> '{config,worker_transport}' = 'claim';

-- +goose StatementBegin
DO $$
DECLARE
    idx_valid boolean;
BEGIN
    SELECT i.indisvalid
      INTO idx_valid
      FROM pg_index i
      JOIN pg_class c ON c.oid = i.indexrelid
      JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = current_schema()
       AND c.relname = 'code_sessions_claim_queue_v2_idx';
    IF idx_valid IS NOT TRUE THEN
        RAISE EXCEPTION 'index code_sessions_claim_queue_v2_idx is invalid; run DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_queue_v2_idx; and retry migration';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS code_sessions_claim_queue_v2_idx;
