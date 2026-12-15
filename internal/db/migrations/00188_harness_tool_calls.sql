-- +goose Up
CREATE TABLE harness_tool_calls (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    session_uuid uuid NOT NULL,
    thread_uuid uuid NOT NULL,
    execution_turn_uuid uuid NOT NULL,
    turn_uuid uuid NOT NULL,
    message_id text NOT NULL,
    call_index integer NOT NULL CHECK (call_index >= 0),
    call_id text NOT NULL,
    tool_name text NOT NULL,
    arguments text NOT NULL,
    approval_required boolean NOT NULL DEFAULT false,
    decision text NOT NULL DEFAULT '' CHECK (decision IN ('', 'allow', 'deny')),
    deny_message text NOT NULL DEFAULT '',
    result_text text,
    result_failed boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (session_uuid, execution_turn_uuid, uuid),
    UNIQUE (session_uuid, thread_uuid, message_id, call_index),
    UNIQUE (session_uuid, thread_uuid, message_id, call_id)
);

CREATE INDEX harness_tool_calls_turn_idx
    ON harness_tool_calls (session_uuid, execution_turn_uuid, id);

CREATE INDEX harness_tool_calls_batch_idx
    ON harness_tool_calls (session_uuid, thread_uuid, message_id, call_index);

DROP INDEX harness_history_tool_uuid_idx;
ALTER TABLE harness_conversation_history
    DROP CONSTRAINT harness_history_tool_scope,
    DROP COLUMN tool_result_failed,
    DROP COLUMN tool_result_text,
    DROP COLUMN tool_uuid,
    DROP COLUMN execution_turn_uuid;

-- +goose Down
ALTER TABLE harness_conversation_history
    ADD COLUMN execution_turn_uuid uuid,
    ADD COLUMN tool_uuid uuid,
    ADD COLUMN tool_result_text text,
    ADD COLUMN tool_result_failed boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT harness_history_tool_scope CHECK ((tool_uuid IS NULL) = (execution_turn_uuid IS NULL));

CREATE UNIQUE INDEX harness_history_tool_uuid_idx
    ON harness_conversation_history (organization_uuid, workspace_uuid, session_uuid, execution_turn_uuid, tool_uuid)
    WHERE tool_uuid IS NOT NULL;

DROP INDEX harness_tool_calls_batch_idx;
DROP INDEX harness_tool_calls_turn_idx;
DROP TABLE harness_tool_calls;
