-- +goose Up
ALTER TABLE harness_thread_state
    ADD COLUMN execution_state text,
    ADD COLUMN wake_pending boolean NOT NULL DEFAULT false,
    ADD COLUMN turn_number integer NOT NULL DEFAULT 0,
    ADD COLUMN step_number integer NOT NULL DEFAULT 1,
    ADD COLUMN attempts integer NOT NULL DEFAULT 0,
    ADD COLUMN task_uuid text,
    ADD COLUMN tool_uuid text,
    ADD COLUMN task_kind text NOT NULL DEFAULT '',
    ADD COLUMN parent_turn_uuid uuid,
    ADD COLUMN delegation_tool_uuid uuid,
    ADD COLUMN resume_input_uuid text,
    ADD COLUMN resume_input_kind text NOT NULL DEFAULT '',
    ADD COLUMN model_started_at timestamptz,
    ADD COLUMN trace_context jsonb,
    ADD COLUMN compaction_state jsonb,
    ADD COLUMN continuation_state jsonb,
    ADD COLUMN llm_retry jsonb;

UPDATE harness_thread_state
SET execution_state = execution->>'state',
    worker_epoch = GREATEST(worker_epoch, COALESCE(CAST(execution->>'worker_epoch' AS bigint), 0)),
    lease_expires_at = COALESCE(
        lease_expires_at,
        CASE
            WHEN lease_token_hash IS NOT NULL AND lease_expires_at IS NULL AND execution->>'lease_until' IS NULL THEN NULL
            ELSE CAST(execution->>'lease_until' AS timestamptz)
        END
    ),
    wake_pending = COALESCE(CAST(execution->>'wake_pending' AS boolean), false),
    turn_number = COALESCE(CAST(execution->>'turn_number' AS integer), 0),
    step_number = COALESCE(CAST(execution->>'step_number' AS integer), 1),
    attempts = COALESCE(CAST(execution->>'attempts' AS integer), 0),
    task_uuid = NULLIF(execution->>'task_uuid', ''),
    tool_uuid = NULLIF(execution->>'tool_uuid', ''),
    task_kind = COALESCE(execution->>'task_kind', ''),
    parent_turn_uuid = CAST(NULLIF(execution->>'parent_turn_uuid', '') AS uuid),
    delegation_tool_uuid = CAST(NULLIF(execution->>'delegation_tool_uuid', '') AS uuid),
    resume_input_uuid = NULLIF(execution->>'resume_input_uuid', ''),
    resume_input_kind = COALESCE(execution->>'resume_input_kind', ''),
    model_started_at = CAST(NULLIF(execution->>'model_started_at', '') AS timestamptz),
    trace_context = NULLIF(jsonb_strip_nulls(jsonb_build_object(
        'trace_id', NULLIF(execution->>'trace_id', ''),
        'turn_span_id', NULLIF(execution->>'turn_span_id', ''),
        'parent_span_id', NULLIF(execution->>'parent_span_id', ''),
        'trace_state', NULLIF(execution->>'trace_state', ''),
        'trace_sampled', CASE WHEN execution ? 'trace_sampled' THEN execution->'trace_sampled' ELSE NULL END,
        'turn_started_at', CASE WHEN execution ? 'turn_started_at' THEN execution->'turn_started_at' ELSE NULL END,
        'segment_started_at', CASE WHEN execution ? 'segment_started_at' THEN execution->'segment_started_at' ELSE NULL END
    )), '{}'::jsonb),
    compaction_state = NULLIF(jsonb_strip_nulls(jsonb_build_object(
        'compact_after_tools', CASE WHEN COALESCE(CAST(execution->>'compact_after_tools' AS boolean), false) THEN to_jsonb(true) ELSE NULL END,
        'pre_compaction_tokens', CASE WHEN COALESCE(CAST(execution->>'pre_compaction_tokens' AS bigint), 0) <> 0 THEN to_jsonb(CAST(execution->>'pre_compaction_tokens' AS bigint)) ELSE NULL END,
        'compactions', CASE WHEN COALESCE(CAST(execution->>'compactions' AS integer), 0) <> 0 THEN to_jsonb(CAST(execution->>'compactions' AS integer)) ELSE NULL END,
        'compact_continue', CASE WHEN COALESCE(CAST(execution->>'compact_continue' AS boolean), false) THEN to_jsonb(true) ELSE NULL END,
        'compaction_report', NULLIF(execution->>'compaction_report', '')
    )), '{}'::jsonb),
    continuation_state = NULLIF(jsonb_strip_nulls(jsonb_build_object(
        'hit_max_tokens', CASE WHEN COALESCE(CAST(execution->>'hit_max_tokens' AS boolean), false) THEN to_jsonb(true) ELSE NULL END,
        'turn_continuations', CASE WHEN COALESCE(CAST(execution->>'turn_continuations' AS integer), 0) <> 0 THEN to_jsonb(CAST(execution->>'turn_continuations' AS integer)) ELSE NULL END,
        'continue_messages', CASE WHEN execution ? 'continue_messages' AND execution->'continue_messages' <> 'null'::jsonb THEN execution->'continue_messages' ELSE NULL END
    )), '{}'::jsonb),
    llm_retry = CASE WHEN execution ? 'llm_retry' AND execution->'llm_retry' <> 'null'::jsonb THEN execution->'llm_retry' ELSE NULL END
WHERE execution IS NOT NULL;

DROP INDEX IF EXISTS idx_harness_thread_state_running_lease;
DROP INDEX IF EXISTS idx_harness_thread_state_running_redis_lease;
DROP INDEX IF EXISTS idx_harness_thread_state_wake_pending;

ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_execution_check,
    DROP COLUMN execution;

ALTER TABLE harness_thread_state
    ADD CONSTRAINT harness_thread_execution_check CHECK (
        (execution_state IS NULL AND execution_input_uuid IS NULL) OR (
            execution_state IS NOT NULL AND execution_input_uuid IS NOT NULL
            AND execution_state IN (
                'pending', 'running', 'waiting_choice', 'waiting_tool', 'waiting_subagent', 'waiting_budget',
                'completed', 'failed', 'interrupted'
            )
            AND (
                (task_uuid IS NULL AND tool_uuid IS NULL AND task_kind = '')
                OR (task_uuid IS NOT NULL AND tool_uuid IS NOT NULL AND task_kind IN ('tool', 'model', 'subagent'))
                OR (task_uuid IS NOT NULL AND tool_uuid IS NULL AND task_kind IN ('compaction', 'compaction_continue', 'turn_continue'))
            )
            AND (
                (thread_uuid = session_uuid AND parent_turn_uuid IS NULL AND delegation_tool_uuid IS NULL)
                OR (thread_uuid <> session_uuid AND parent_turn_uuid IS NOT NULL AND delegation_tool_uuid IS NOT NULL)
            )
        )
    );

CREATE INDEX idx_harness_thread_state_running_lease
    ON harness_thread_state (lease_expires_at)
    WHERE execution_state = 'running' AND lease_expires_at IS NOT NULL;

CREATE INDEX idx_harness_thread_state_running_redis_lease
    ON harness_thread_state (lease_claimed_at)
    WHERE execution_state = 'running' AND lease_token_hash IS NOT NULL AND lease_expires_at IS NULL;

CREATE INDEX idx_harness_thread_state_wake_pending
    ON harness_thread_state (fallback_at, next_dispatch_at, id)
    WHERE wake_pending;

ALTER TABLE harness_thread_state SET (
    fillfactor = 70,
    autovacuum_vacuum_scale_factor = 0.02,
    autovacuum_analyze_scale_factor = 0.02
);

-- +goose Down
ALTER TABLE harness_thread_state RESET (
    fillfactor,
    autovacuum_vacuum_scale_factor,
    autovacuum_analyze_scale_factor
);

DROP INDEX IF EXISTS idx_harness_thread_state_wake_pending;
DROP INDEX IF EXISTS idx_harness_thread_state_running_redis_lease;
DROP INDEX IF EXISTS idx_harness_thread_state_running_lease;

ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_execution_check,
    ADD COLUMN execution jsonb;

UPDATE harness_thread_state
SET execution = jsonb_strip_nulls(jsonb_build_object(
        'state', execution_state,
        'worker_epoch', worker_epoch,
        'attempts', attempts,
        'turn_number', turn_number,
        'step_number', step_number,
        'task_uuid', task_uuid,
        'tool_uuid', tool_uuid,
        'task_kind', task_kind,
        'parent_turn_uuid', parent_turn_uuid,
        'delegation_tool_uuid', delegation_tool_uuid,
        'resume_input_uuid', resume_input_uuid,
        'resume_input_kind', NULLIF(resume_input_kind, ''),
        'wake_pending', CASE WHEN wake_pending THEN true ELSE NULL END,
        'model_started_at', model_started_at,
        'lease_until', lease_expires_at,
        'llm_retry', llm_retry
    ))
    || COALESCE(trace_context, '{}'::jsonb)
    || COALESCE(compaction_state, '{}'::jsonb)
    || COALESCE(continuation_state, '{}'::jsonb)
WHERE execution_state IS NOT NULL;

ALTER TABLE harness_thread_state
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

CREATE INDEX idx_harness_thread_state_running_lease
    ON harness_thread_state (lease_expires_at)
    WHERE (execution->>'state') = 'running' AND lease_expires_at IS NOT NULL;

CREATE INDEX idx_harness_thread_state_running_redis_lease
    ON harness_thread_state (lease_claimed_at)
    WHERE (execution->>'state') = 'running' AND lease_token_hash IS NOT NULL AND lease_expires_at IS NULL;

CREATE INDEX idx_harness_thread_state_wake_pending
    ON harness_thread_state (fallback_at, next_dispatch_at, id)
    WHERE (execution->>'wake_pending') = 'true';

ALTER TABLE harness_thread_state
    DROP COLUMN llm_retry,
    DROP COLUMN continuation_state,
    DROP COLUMN compaction_state,
    DROP COLUMN trace_context,
    DROP COLUMN model_started_at,
    DROP COLUMN resume_input_kind,
    DROP COLUMN resume_input_uuid,
    DROP COLUMN delegation_tool_uuid,
    DROP COLUMN parent_turn_uuid,
    DROP COLUMN task_kind,
    DROP COLUMN tool_uuid,
    DROP COLUMN task_uuid,
    DROP COLUMN attempts,
    DROP COLUMN step_number,
    DROP COLUMN turn_number,
    DROP COLUMN wake_pending,
    DROP COLUMN execution_state;
