-- +goose Up
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION guard_harness_history_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'harness_conversation_history is append-only';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF current_setting('oma.allow_history_session_delete', true) = 'on' THEN
            RETURN OLD;
        END IF;
        IF current_setting('oma.allow_history_prune', true) = 'on' AND EXISTS (
            SELECT 1 FROM harness_thread_hierarchy h
            WHERE h.session_uuid = OLD.session_uuid
              AND h.thread_uuid = OLD.thread_uuid
              AND OLD.entry_seq <= h.sealed_through_seq
              AND OLD.entry_seq <= h.compacted_through_seq
        ) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'harness_conversation_history rows cannot be deleted individually';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION guard_harness_history_immutable() RETURNS trigger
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
