-- +goose Up
ALTER TABLE harness_thread_hierarchy
    VALIDATE CONSTRAINT harness_thread_archive_watermark_check;

-- +goose Down
ALTER TABLE harness_thread_hierarchy
    DROP CONSTRAINT harness_thread_archive_watermark_check;

ALTER TABLE harness_thread_hierarchy
    ADD CONSTRAINT harness_thread_archive_watermark_check CHECK (
        pruned_through_seq >= 0
        AND pruned_through_seq <= sealed_through_seq
        AND sealed_through_seq <= tail_seq
        AND pruned_through_seq <= compacted_through_seq
    ) NOT VALID;
