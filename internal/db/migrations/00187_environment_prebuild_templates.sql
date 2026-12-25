-- +goose Up
CREATE TABLE IF NOT EXISTS environment_prebuild_templates (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid(),
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    environment_uuid uuid NOT NULL,
    build_job_id bigint,
    api_url text NOT NULL DEFAULT '',
    template_id text NOT NULL,
    remote_job_id text NOT NULL DEFAULT '',
    state text NOT NULL,
    unreferenced_reason text NOT NULL DEFAULT '',
    unreferenced_at timestamptz,
    next_attempt_at timestamptz,
    attempt_count integer NOT NULL DEFAULT 0,
    last_attempt_at timestamptz,
    last_error text NOT NULL DEFAULT '',
    last_http_status integer,
    deleted_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT environment_prebuild_templates_uuid_key UNIQUE (uuid),
    CONSTRAINT environment_prebuild_templates_template_id_key UNIQUE (template_id),
    CONSTRAINT environment_prebuild_templates_state_check CHECK (state IN ('building', 'active', 'pending_delete', 'deleting', 'deleted', 'failed')),
    CONSTRAINT environment_prebuild_templates_template_id_nonempty CHECK (template_id <> ''),
    CONSTRAINT environment_prebuild_templates_attempt_count_nonneg CHECK (attempt_count >= 0)
);

CREATE INDEX IF NOT EXISTS environment_prebuild_templates_env_live_v1_idx
    ON environment_prebuild_templates (workspace_uuid, environment_uuid, state)
    WHERE state IN ('building', 'active');

CREATE INDEX IF NOT EXISTS environment_prebuild_templates_gc_due_v1_idx
    ON environment_prebuild_templates (api_url, state, uuid)
    WHERE state IN ('pending_delete', 'deleting');

CREATE INDEX IF NOT EXISTS environment_prebuild_templates_building_v1_idx
    ON environment_prebuild_templates (created_at, uuid)
    WHERE state = 'building';

CREATE INDEX IF NOT EXISTS environments_resolved_template_v1_idx
    ON environments (resolved_template)
    WHERE resolved_template <> '';

CREATE INDEX IF NOT EXISTS environment_sandboxes_template_live_v1_idx
    ON environment_sandboxes (template, created_at)
    WHERE state IN ('creating', 'running', 'stopping');

INSERT INTO environment_prebuild_templates (
    organization_uuid,
    workspace_uuid,
    environment_uuid,
    build_job_id,
    api_url,
    template_id,
    state,
    unreferenced_reason,
    unreferenced_at,
    created_at,
    updated_at
)
SELECT DISTINCT ON (e.resolved_template)
    e.organization_uuid,
    e.workspace_uuid,
    e.uuid,
    e.resolved_build_job_id,
    '',
    e.resolved_template,
    CASE
        WHEN e.deleted_at IS NULL AND e.archived_at IS NULL THEN 'active'
        ELSE 'pending_delete'
    END,
    CASE
        WHEN e.deleted_at IS NOT NULL THEN 'environment_deleted'
        WHEN e.archived_at IS NOT NULL THEN 'environment_archived'
        ELSE ''
    END,
    CASE
        WHEN e.deleted_at IS NOT NULL THEN e.deleted_at
        WHEN e.archived_at IS NOT NULL THEN e.archived_at
        ELSE NULL
    END,
    COALESCE(e.updated_at, NOW()),
    NOW()
FROM environments e
WHERE e.resolved_build_job_id IS NOT NULL
  AND e.resolved_template <> ''
  AND e.resolved_template <> 'managed-agent-sandbox'
ORDER BY e.resolved_template,
         (e.deleted_at IS NULL AND e.archived_at IS NULL) DESC,
         e.updated_at DESC,
         e.uuid DESC
ON CONFLICT (template_id) DO NOTHING;

-- +goose Down
DROP INDEX IF EXISTS environment_sandboxes_template_live_v1_idx;
DROP INDEX IF EXISTS environments_resolved_template_v1_idx;
DROP INDEX IF EXISTS environment_prebuild_templates_building_v1_idx;
DROP INDEX IF EXISTS environment_prebuild_templates_gc_due_v1_idx;
DROP INDEX IF EXISTS environment_prebuild_templates_env_live_v1_idx;
DROP TABLE IF EXISTS environment_prebuild_templates;
