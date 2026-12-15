-- +goose Up
ALTER TABLE harness_tool_calls
    DROP CONSTRAINT IF EXISTS harness_tool_calls_dispatch_state_check;

ALTER TABLE harness_tool_calls
    ADD CONSTRAINT harness_tool_calls_dispatch_state_check
    CHECK (dispatch_state IN ('', 'pending_approval', 'queued', 'waiting_sandbox', 'dispatched', 'completed', 'cancelled'));

ALTER TABLE harness_tool_calls
    ADD COLUMN dispatch_attempt integer NOT NULL DEFAULT 0,
    ADD COLUMN sandbox_provision_generation bigint NOT NULL DEFAULT 0;

CREATE INDEX harness_tool_calls_waiting_sandbox_idx
    ON harness_tool_calls (session_uuid, id)
    WHERE pool = 'sandbox' AND dispatch_state = 'waiting_sandbox' AND result_text IS NULL;

CREATE TABLE harness_sandbox_provisions (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    code_session_uuid uuid NOT NULL,
    generation bigint NOT NULL,
    state text NOT NULL CHECK (state IN ('queued', 'running', 'ready', 'failed', 'cancelled')),
    attempt integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 3,
    deadline_at timestamptz NOT NULL,
    worker_uuid uuid,
    sandbox_uuid uuid,
    next_retry_at timestamptz NOT NULL DEFAULT NOW(),
    published_at timestamptz,
    lease_expires_at timestamptz,
    last_error text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT NOW(),
    updated_at timestamptz NOT NULL DEFAULT NOW(),
    UNIQUE (code_session_uuid, generation)
);

CREATE UNIQUE INDEX harness_sandbox_provisions_active_code_session_idx
    ON harness_sandbox_provisions (code_session_uuid)
    WHERE state IN ('queued', 'running');

CREATE INDEX harness_sandbox_provisions_outbox_idx
    ON harness_sandbox_provisions (next_retry_at, id)
    WHERE state = 'queued' AND published_at IS NULL;

CREATE INDEX harness_sandbox_provisions_lease_idx
    ON harness_sandbox_provisions (lease_expires_at, id)
    WHERE state = 'running' AND lease_expires_at IS NOT NULL;

CREATE INDEX harness_sandbox_provisions_session_idx
    ON harness_sandbox_provisions (session_uuid, generation DESC);

-- +goose Down
DROP INDEX harness_sandbox_provisions_session_idx;
DROP INDEX harness_sandbox_provisions_lease_idx;
DROP INDEX harness_sandbox_provisions_outbox_idx;
DROP INDEX harness_sandbox_provisions_active_code_session_idx;
DROP TABLE harness_sandbox_provisions;
DROP INDEX harness_tool_calls_waiting_sandbox_idx;
ALTER TABLE harness_tool_calls
    DROP COLUMN sandbox_provision_generation,
    DROP COLUMN dispatch_attempt;
ALTER TABLE harness_tool_calls
    DROP CONSTRAINT IF EXISTS harness_tool_calls_dispatch_state_check;
ALTER TABLE harness_tool_calls
    ADD CONSTRAINT harness_tool_calls_dispatch_state_check
    CHECK (dispatch_state IN ('', 'pending_approval', 'queued', 'dispatched', 'completed', 'cancelled'));
