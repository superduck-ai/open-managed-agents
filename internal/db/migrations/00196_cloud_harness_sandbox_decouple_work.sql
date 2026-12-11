-- +goose Up
ALTER TABLE environment_sandboxes
    ADD COLUMN session_uuid uuid,
    ADD COLUMN code_session_uuid uuid;

UPDATE environment_sandboxes sandbox
SET session_uuid = work.session_uuid,
    code_session_uuid = (
        SELECT code.uuid
        FROM code_sessions code
        WHERE code.organization_uuid = work.organization_uuid
          AND code.workspace_uuid = work.workspace_uuid
          AND code.environment_uuid = work.environment_uuid
          AND code.session_uuid = work.session_uuid
        ORDER BY code.created_at DESC, code.uuid DESC
        LIMIT 1
    )
FROM environment_work work
WHERE sandbox.work_uuid = work.uuid
  AND sandbox.session_uuid IS NULL;

CREATE INDEX environment_sandboxes_session_v1_idx
    ON environment_sandboxes (workspace_uuid, session_uuid)
    WHERE session_uuid IS NOT NULL;

CREATE INDEX environment_sandboxes_code_session_v1_idx
    ON environment_sandboxes (workspace_uuid, code_session_uuid, created_at DESC, uuid DESC)
    WHERE code_session_uuid IS NOT NULL;

-- +goose Down
DROP INDEX environment_sandboxes_code_session_v1_idx;
DROP INDEX environment_sandboxes_session_v1_idx;
ALTER TABLE environment_sandboxes
    DROP COLUMN code_session_uuid,
    DROP COLUMN session_uuid;
