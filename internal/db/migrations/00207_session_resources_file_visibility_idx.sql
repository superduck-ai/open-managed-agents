-- +goose Up
CREATE INDEX IF NOT EXISTS session_resources_file_visibility_v1_idx
    ON session_resources (workspace_uuid, file_uuid)
    WHERE file_uuid IS NOT NULL
      AND (file_ownership IN ('owned', 'referenced') OR resource_type = 'skill_archive');

-- +goose Down
DROP INDEX IF EXISTS session_resources_file_visibility_v1_idx;
