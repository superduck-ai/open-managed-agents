-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM harness_conversation_history LIMIT 1)
       OR EXISTS (SELECT 1 FROM harness_compaction_summaries LIMIT 1)
       OR EXISTS (
           SELECT 1 FROM harness_thread_state
           WHERE jsonb_array_length(image_offloads) > 0
              OR jsonb_array_length(tool_prunes) > 0
           LIMIT 1
       ) THEN
        RAISE EXCEPTION 'migration 00222 requires empty legacy harness transcript tables';
    END IF;
END
$$;
-- +goose StatementEnd
DROP TRIGGER IF EXISTS harness_history_update ON harness_conversation_history;
DROP TRIGGER IF EXISTS harness_history_delete ON harness_conversation_history;
DROP FUNCTION IF EXISTS advance_harness_history_epoch();

DROP TABLE IF EXISTS harness_compaction_summaries;

ALTER TABLE harness_thread_hierarchy
    DROP COLUMN IF EXISTS history_epoch;

ALTER TABLE harness_thread_state
    DROP COLUMN IF EXISTS image_offloads,
    DROP COLUMN IF EXISTS tool_prunes;

ALTER TABLE harness_thread_hierarchy
    RENAME COLUMN message_count TO tail_seq;
ALTER TABLE harness_thread_hierarchy
    RENAME COLUMN spawn_message_seq TO spawn_entry_seq;

ALTER TABLE harness_thread_hierarchy
    ADD COLUMN checkpoint_seq bigint NOT NULL DEFAULT 0 CHECK (checkpoint_seq >= 0),
    ADD COLUMN compacted_through_seq bigint NOT NULL DEFAULT 0 CHECK (compacted_through_seq >= 0),
    ADD COLUMN latest_message_at timestamptz,
    ADD CONSTRAINT harness_thread_watermark_order_check
        CHECK (compacted_through_seq <= checkpoint_seq AND checkpoint_seq <= tail_seq);

ALTER TABLE harness_conversation_history
    RENAME COLUMN message_seq TO entry_seq;
ALTER TABLE harness_conversation_history
    RENAME COLUMN message_id TO entry_id;
ALTER TABLE harness_conversation_history
    RENAME COLUMN message_data TO entry_data;

ALTER TABLE harness_conversation_history
    ADD COLUMN entry_kind text NOT NULL DEFAULT 'message'
        CHECK (entry_kind IN (
            'message',
            'turn_discarded',
            'compaction_checkpoint',
            'image_offload',
            'tool_prune'
        ));

CREATE INDEX harness_history_checkpoint_idx
    ON harness_conversation_history (session_uuid, thread_uuid, entry_seq DESC)
    WHERE entry_kind = 'compaction_checkpoint';

CREATE INDEX harness_history_discarded_turn_idx
    ON harness_conversation_history (session_uuid, thread_uuid, turn_uuid)
    WHERE entry_kind = 'turn_discarded';

-- +goose StatementBegin
CREATE FUNCTION guard_harness_history_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'harness_conversation_history is append-only';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF current_setting('oma.allow_history_session_delete', true) = 'on' THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'harness_conversation_history rows cannot be deleted individually';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER harness_history_no_update
    BEFORE UPDATE ON harness_conversation_history
    FOR EACH ROW EXECUTE FUNCTION guard_harness_history_immutable();

CREATE TRIGGER harness_history_no_delete
    BEFORE DELETE ON harness_conversation_history
    FOR EACH ROW EXECUTE FUNCTION guard_harness_history_immutable();

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM harness_conversation_history
        WHERE entry_kind <> 'message'
        LIMIT 1
    ) THEN
        RAISE EXCEPTION 'migration 00222 cannot downgrade threads containing non-message transcript entries';
    END IF;
END
$$;
-- +goose StatementEnd
DROP TRIGGER IF EXISTS harness_history_no_delete ON harness_conversation_history;
DROP TRIGGER IF EXISTS harness_history_no_update ON harness_conversation_history;
DROP FUNCTION IF EXISTS guard_harness_history_immutable();

DROP INDEX IF EXISTS harness_history_discarded_turn_idx;
DROP INDEX IF EXISTS harness_history_checkpoint_idx;

ALTER TABLE harness_conversation_history
    DROP COLUMN IF EXISTS entry_kind;

ALTER TABLE harness_conversation_history
    RENAME COLUMN entry_data TO message_data;
ALTER TABLE harness_conversation_history
    RENAME COLUMN entry_id TO message_id;
ALTER TABLE harness_conversation_history
    RENAME COLUMN entry_seq TO message_seq;

ALTER TABLE harness_thread_hierarchy
    DROP CONSTRAINT IF EXISTS harness_thread_watermark_order_check,
    DROP COLUMN IF EXISTS latest_message_at,
    DROP COLUMN IF EXISTS compacted_through_seq,
    DROP COLUMN IF EXISTS checkpoint_seq;

ALTER TABLE harness_thread_hierarchy
    RENAME COLUMN spawn_entry_seq TO spawn_message_seq;
ALTER TABLE harness_thread_hierarchy
    RENAME COLUMN tail_seq TO message_count;

ALTER TABLE harness_thread_state
    ADD COLUMN image_offloads jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN tool_prunes jsonb NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE harness_thread_hierarchy
    ADD COLUMN history_epoch bigint NOT NULL DEFAULT 1 CHECK (history_epoch > 0);

CREATE TABLE harness_compaction_summaries (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_uuid uuid NOT NULL,
    thread_uuid uuid NOT NULL,
    up_to_seq bigint NOT NULL CHECK (up_to_seq >= 0),
    summary text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT harness_compaction_summaries_session_thread_seq_unique UNIQUE (session_uuid, thread_uuid, up_to_seq)
);

-- +goose StatementBegin
CREATE FUNCTION advance_harness_history_epoch() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE harness_thread_hierarchy h
    SET history_epoch = h.history_epoch + 1
    FROM (SELECT DISTINCT session_uuid, thread_uuid FROM previous_messages) changed
    WHERE h.session_uuid = changed.session_uuid AND h.thread_uuid = changed.thread_uuid;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER harness_history_delete
    AFTER DELETE ON harness_conversation_history
    REFERENCING OLD TABLE AS previous_messages
    FOR EACH STATEMENT EXECUTE FUNCTION advance_harness_history_epoch();

CREATE TRIGGER harness_history_update
    AFTER UPDATE ON harness_conversation_history
    REFERENCING OLD TABLE AS previous_messages
    FOR EACH STATEMENT EXECUTE FUNCTION advance_harness_history_epoch();
