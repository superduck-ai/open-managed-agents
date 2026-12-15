-- +goose Up
ALTER TABLE harness_compaction_summaries
    DROP COLUMN organization_uuid,
    DROP COLUMN workspace_uuid,
    ADD CONSTRAINT harness_compaction_summaries_session_thread_seq_unique UNIQUE (session_uuid, thread_uuid, up_to_seq);

-- +goose Down
ALTER TABLE harness_compaction_summaries
    DROP CONSTRAINT harness_compaction_summaries_session_thread_seq_unique,
    ADD COLUMN organization_uuid uuid,
    ADD COLUMN workspace_uuid uuid;

UPDATE harness_compaction_summaries s
SET organization_uuid = h.organization_uuid,
    workspace_uuid = h.workspace_uuid
FROM harness_thread_hierarchy h
WHERE h.session_uuid = s.session_uuid AND h.thread_uuid = s.thread_uuid;

ALTER TABLE harness_compaction_summaries
    ALTER COLUMN organization_uuid SET NOT NULL,
    ALTER COLUMN workspace_uuid SET NOT NULL,
    ADD UNIQUE (organization_uuid, workspace_uuid, session_uuid, thread_uuid, up_to_seq);
