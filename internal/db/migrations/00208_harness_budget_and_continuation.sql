-- +goose Up
ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_execution_check,
    ADD CONSTRAINT harness_thread_execution_check CHECK (
        (execution IS NULL AND execution_input_uuid IS NULL) OR (
            execution IS NOT NULL AND execution_input_uuid IS NOT NULL
            AND execution ?& ARRAY['state', 'worker_epoch', 'attempts', 'task_kind']
            AND COALESCE(execution->>'state', '') IN (
                'pending', 'running', 'waiting_choice', 'waiting_tool', 'waiting_subagent', 'waiting_budget',
                'completed', 'failed', 'interrupted'
            )
            AND (
                (execution->>'task_uuid' IS NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', 'invalid') = '')
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NOT NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('tool', 'model', 'subagent'))
                OR (execution->>'task_uuid' IS NOT NULL AND execution->>'tool_uuid' IS NULL
                    AND COALESCE(execution->>'task_kind', '') IN ('compaction', 'compaction_continue', 'turn_continue'))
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

-- +goose Down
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
