-- +goose Up
ALTER TABLE harness_thread_hierarchy
    ADD COLUMN sealed_through_seq bigint NOT NULL DEFAULT 0,
    ADD COLUMN pruned_through_seq bigint NOT NULL DEFAULT 0,
    ADD COLUMN pruned_latest_message_at timestamptz,
    ADD CONSTRAINT harness_thread_archive_watermark_check CHECK (
        pruned_through_seq >= 0
        AND pruned_through_seq <= sealed_through_seq
        AND sealed_through_seq <= tail_seq
        AND pruned_through_seq <= compacted_through_seq
    ) NOT VALID;

CREATE TABLE harness_transcript_segments (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    thread_uuid uuid NOT NULL,
    from_seq bigint NOT NULL CHECK (from_seq > 0),
    to_seq bigint NOT NULL,
    entry_count int NOT NULL,
    codec text NOT NULL CHECK (codec IN ('jsonl+zstd.v1')),
    bucket text NOT NULL,
    object_key text NOT NULL,
    size_bytes bigint NOT NULL CHECK (size_bytes > 0),
    raw_bytes bigint NOT NULL CHECK (raw_bytes > 0),
    sha256 text NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'attached', 'deleting')),
    owner_token uuid,
    owner_expires_at timestamptz,
    delete_after timestamptz,
    cleanup_enqueued_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (to_seq >= from_seq AND entry_count = to_seq - from_seq + 1),
    CHECK ((state = 'pending') = (owner_token IS NOT NULL AND owner_expires_at IS NOT NULL)),
    CHECK ((state = 'deleting') = (delete_after IS NOT NULL))
);

CREATE UNIQUE INDEX harness_transcript_segments_pending_key
    ON harness_transcript_segments (session_uuid, thread_uuid)
    WHERE state = 'pending';

CREATE UNIQUE INDEX harness_transcript_segments_range_key
    ON harness_transcript_segments (session_uuid, thread_uuid, from_seq)
    WHERE state <> 'deleting';

CREATE INDEX harness_transcript_segments_expired_pending_idx
    ON harness_transcript_segments (owner_expires_at)
    WHERE state = 'pending';

CREATE INDEX harness_transcript_segments_cleanup_idx
    ON harness_transcript_segments (delete_after, uuid)
    WHERE state = 'deleting';

CREATE INDEX harness_transcript_segments_session_idx
    ON harness_transcript_segments (session_uuid);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM harness_thread_hierarchy WHERE pruned_through_seq > 0 LIMIT 1) THEN
        RAISE EXCEPTION 'migration 00223 cannot downgrade threads with pruned transcript history';
    END IF;
    IF EXISTS (SELECT 1 FROM harness_transcript_segments LIMIT 1) THEN
        RAISE EXCEPTION 'migration 00223 cannot downgrade with existing transcript segments';
    END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS harness_transcript_segments;

ALTER TABLE harness_thread_hierarchy
    DROP CONSTRAINT IF EXISTS harness_thread_archive_watermark_check,
    DROP COLUMN IF EXISTS pruned_latest_message_at,
    DROP COLUMN IF EXISTS pruned_through_seq,
    DROP COLUMN IF EXISTS sealed_through_seq;
