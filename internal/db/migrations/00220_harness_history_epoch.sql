-- +goose Up
ALTER TABLE harness_thread_hierarchy
    ADD COLUMN history_epoch bigint NOT NULL DEFAULT 1 CHECK (history_epoch > 0);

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

-- +goose Down
DROP TRIGGER harness_history_update ON harness_conversation_history;
DROP TRIGGER harness_history_delete ON harness_conversation_history;
DROP FUNCTION advance_harness_history_epoch();
ALTER TABLE harness_thread_hierarchy DROP COLUMN history_epoch;
