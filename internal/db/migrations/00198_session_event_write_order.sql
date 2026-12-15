-- +goose Up
ALTER TABLE session_threads
    ADD COLUMN public_event_seq bigint NOT NULL DEFAULT 0;

ALTER TABLE session_events
    ADD COLUMN thread_seq bigint NOT NULL DEFAULT 0;

CREATE INDEX session_events_write_order_idx
    ON session_events (workspace_uuid, session_external_id, id)
    WHERE deleted_at IS NULL AND processed_at IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS session_events_write_order_idx;

ALTER TABLE session_events
    DROP COLUMN IF EXISTS thread_seq;

ALTER TABLE session_threads
    DROP COLUMN IF EXISTS public_event_seq;
