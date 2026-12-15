-- +goose Up
ALTER TABLE harness_thread_state
    DROP COLUMN organization_uuid,
    DROP COLUMN workspace_uuid,
    ADD CONSTRAINT harness_thread_state_session_thread_unique UNIQUE (session_uuid, thread_uuid);

-- +goose Down
ALTER TABLE harness_thread_state
    DROP CONSTRAINT harness_thread_state_session_thread_unique,
    ADD COLUMN organization_uuid uuid,
    ADD COLUMN workspace_uuid uuid;

UPDATE harness_thread_state t
SET organization_uuid = s.organization_uuid,
    workspace_uuid = s.workspace_uuid
FROM sessions s
WHERE s.uuid = t.session_uuid;

ALTER TABLE harness_thread_state
    ALTER COLUMN organization_uuid SET NOT NULL,
    ALTER COLUMN workspace_uuid SET NOT NULL,
    ADD UNIQUE (organization_uuid, workspace_uuid, session_uuid, thread_uuid);
