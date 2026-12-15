-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN lease_token_hash text,
    ADD COLUMN lease_expires_at timestamptz,
    ADD COLUMN worker_epoch bigint NOT NULL DEFAULT 0;

CREATE UNIQUE INDEX harness_thread_state_lease_token_idx
    ON harness_thread_state (lease_token_hash)
    WHERE lease_token_hash IS NOT NULL;

UPDATE harness_thread_state
SET execution = execution - ARRAY[
    'subagent_thread_uuid',
    'delegation_tool_uuid',
    'subagent_compact_after_tools',
    'subagent_pre_compaction_tokens',
    'subagent_compactions'
]
WHERE execution IS NOT NULL;

ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_execution_check,
    ADD CONSTRAINT harness_thread_execution_check CHECK (
        (execution IS NULL AND execution_input_uuid IS NULL) OR (
            execution IS NOT NULL AND execution_input_uuid IS NOT NULL
            AND execution ?& ARRAY['state', 'worker_epoch', 'attempts', 'task_kind']
            AND COALESCE(execution->>'state', '') IN (
                'pending', 'running', 'waiting_choice', 'waiting_tool', 'waiting_subagent',
                'completed', 'failed', 'interrupted'
            )
            AND (
                (execution->>'task_uuid' IS NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', 'invalid') = '')
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NOT NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('tool', 'model', 'subagent'))
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('compaction', 'compaction_continue'))
            )
            AND (
                (thread_uuid = session_uuid
                    AND execution->>'parent_turn_uuid' IS NULL
                    AND execution->>'delegation_tool_uuid' IS NULL)
                OR (thread_uuid <> session_uuid
                    AND execution->>'parent_turn_uuid' IS NOT NULL
                    AND execution->>'delegation_tool_uuid' IS NOT NULL)
            )
        )
    );

ALTER TABLE harness_turns
    ADD COLUMN parent_turn_uuid uuid,
    ADD COLUMN delegation_tool_uuid uuid,
    ADD CONSTRAINT harness_turns_thread_scope_check CHECK (
        (thread_uuid = session_uuid AND parent_turn_uuid IS NULL AND delegation_tool_uuid IS NULL)
        OR (thread_uuid <> session_uuid AND parent_turn_uuid IS NOT NULL AND delegation_tool_uuid IS NOT NULL)
    );

ALTER TABLE harness_tool_calls
    ADD COLUMN subagent_thread_uuid uuid;

-- +goose Down
ALTER TABLE harness_tool_calls
    DROP COLUMN subagent_thread_uuid;

ALTER TABLE harness_turns
    DROP CONSTRAINT harness_turns_thread_scope_check,
    DROP COLUMN delegation_tool_uuid,
    DROP COLUMN parent_turn_uuid;

UPDATE harness_thread_state
SET execution = NULL, execution_input_uuid = NULL
WHERE thread_uuid <> session_uuid AND execution IS NOT NULL;

UPDATE harness_thread_state
SET execution = jsonb_set(execution, '{state}', '"interrupted"')
WHERE execution->>'state' = 'waiting_subagent';

ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_execution_check,
    ADD CONSTRAINT harness_thread_execution_check CHECK (
        (execution IS NULL AND execution_input_uuid IS NULL) OR (
            execution IS NOT NULL AND execution_input_uuid IS NOT NULL AND thread_uuid = session_uuid
            AND execution ?& ARRAY['state', 'worker_epoch', 'attempts', 'task_kind']
            AND COALESCE(execution->>'state', '') IN ('pending', 'running', 'waiting_choice', 'waiting_tool', 'completed', 'failed', 'interrupted')
            AND (
                (execution->>'task_uuid' IS NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', 'invalid') = '')
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NOT NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('tool', 'model', 'subagent'))
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('compaction', 'compaction_continue'))
            )
            AND (
                (execution->>'subagent_thread_uuid' IS NULL AND execution->>'delegation_tool_uuid' IS NULL
                    AND execution->>'task_kind' <> 'subagent')
                OR (execution->>'subagent_thread_uuid' IS NOT NULL AND execution->>'delegation_tool_uuid' IS NOT NULL)
            )
        )
    );

DROP INDEX harness_thread_state_lease_token_idx;

ALTER TABLE harness_thread_state
    DROP COLUMN worker_epoch,
    DROP COLUMN lease_expires_at,
    DROP COLUMN lease_token_hash;
