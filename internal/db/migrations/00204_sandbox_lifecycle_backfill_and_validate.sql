-- +goose NO TRANSACTION
-- +goose Up
UPDATE environment_sandboxes
SET phase_state = CASE
        WHEN state = 'stopping' THEN 'stopping'
        WHEN state = 'running' THEN 'idle_running'
        ELSE 'preparing'
    END,
    phase_started_at = COALESCE(updated_at, created_at)
WHERE state IN ('running', 'stopping');

ALTER TABLE environment_sandboxes VALIDATE CONSTRAINT environment_sandboxes_state_check;
ALTER TABLE environment_sandboxes VALIDATE CONSTRAINT environment_sandboxes_phase_state_check;

-- +goose Down
SELECT 1;
