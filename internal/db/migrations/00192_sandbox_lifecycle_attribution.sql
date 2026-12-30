-- +goose Up
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'paused', 'stopping', 'stopped', 'failed')) NOT VALID;

ALTER TABLE environment_sandboxes
    ADD COLUMN IF NOT EXISTS phase_state text NOT NULL DEFAULT 'preparing',
    ADD COLUMN IF NOT EXISTS phase_started_at timestamptz NOT NULL DEFAULT NOW(),
    ADD COLUMN IF NOT EXISTS lease_expires_at timestamptz,
    ADD COLUMN IF NOT EXISTS pause_pending_until timestamptz;

ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_phase_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_phase_state_check
    CHECK (phase_state IN ('preparing', 'tool_executing', 'port_serving', 'idle_running', 'paused', 'stopping', 'terminal')) NOT VALID;

-- +goose Down
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_phase_state_check;

ALTER TABLE environment_sandboxes
    DROP COLUMN IF EXISTS pause_pending_until,
    DROP COLUMN IF EXISTS lease_expires_at,
    DROP COLUMN IF EXISTS phase_started_at,
    DROP COLUMN IF EXISTS phase_state;

UPDATE environment_sandboxes SET state = 'running' WHERE state = 'paused';
ALTER TABLE environment_sandboxes DROP CONSTRAINT IF EXISTS environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes
    ADD CONSTRAINT environment_sandboxes_state_check
    CHECK (state IN ('creating', 'running', 'stopping', 'stopped', 'failed'));
