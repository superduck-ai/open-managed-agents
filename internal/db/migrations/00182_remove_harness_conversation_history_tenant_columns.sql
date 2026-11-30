-- +goose Up
ALTER TABLE harness_conversation_history
    DROP COLUMN organization_uuid,
    DROP COLUMN workspace_uuid,
    ADD CONSTRAINT harness_conversation_history_session_thread_seq_unique UNIQUE (session_uuid, thread_uuid, message_seq),
    ADD CONSTRAINT harness_conversation_history_session_thread_msg_unique UNIQUE (session_uuid, thread_uuid, message_id);

CREATE INDEX harness_history_turn_idx
    ON harness_conversation_history (session_uuid, thread_uuid, turn_uuid)
    WHERE turn_uuid IS NOT NULL;

-- +goose Down
DROP INDEX harness_history_turn_idx;

ALTER TABLE harness_conversation_history
    DROP CONSTRAINT harness_conversation_history_session_thread_msg_unique,
    DROP CONSTRAINT harness_conversation_history_session_thread_seq_unique,
    ADD COLUMN organization_uuid uuid,
    ADD COLUMN workspace_uuid uuid;

UPDATE harness_conversation_history m
SET organization_uuid = h.organization_uuid,
    workspace_uuid = h.workspace_uuid
FROM harness_thread_hierarchy h
WHERE h.session_uuid = m.session_uuid AND h.thread_uuid = m.thread_uuid;

ALTER TABLE harness_conversation_history
    ALTER COLUMN organization_uuid SET NOT NULL,
    ALTER COLUMN workspace_uuid SET NOT NULL,
    ADD UNIQUE (organization_uuid, workspace_uuid, session_uuid, thread_uuid, message_seq),
    ADD UNIQUE (organization_uuid, workspace_uuid, session_uuid, thread_uuid, message_id);

CREATE INDEX harness_history_turn_idx
    ON harness_conversation_history (organization_uuid, workspace_uuid, session_uuid, thread_uuid, turn_uuid)
    WHERE turn_uuid IS NOT NULL;
