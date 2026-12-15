-- +goose Up
ALTER TABLE harness_thread_hierarchy
    DROP COLUMN organization_uuid,
    DROP COLUMN workspace_uuid;

CREATE INDEX harness_thread_session_idx
    ON harness_thread_hierarchy (session_uuid);

-- +goose Down
DROP INDEX harness_thread_session_idx;

ALTER TABLE harness_thread_hierarchy
    ADD COLUMN organization_uuid uuid,
    ADD COLUMN workspace_uuid uuid;

UPDATE harness_thread_hierarchy h
SET organization_uuid = s.organization_uuid,
    workspace_uuid = s.workspace_uuid
FROM sessions s
WHERE s.uuid = h.session_uuid;

ALTER TABLE harness_thread_hierarchy
    ALTER COLUMN organization_uuid SET NOT NULL,
    ALTER COLUMN workspace_uuid SET NOT NULL;

CREATE INDEX harness_thread_session_idx
    ON harness_thread_hierarchy (organization_uuid, workspace_uuid, session_uuid);
