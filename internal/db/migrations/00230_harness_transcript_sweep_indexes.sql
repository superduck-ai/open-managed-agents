-- +goose NO TRANSACTION

-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_thread_hierarchy_unsealed_idx
    ON harness_thread_hierarchy (thread_uuid)
    WHERE (tail_seq > sealed_through_seq) IS TRUE;

CREATE STATISTICS IF NOT EXISTS harness_thread_hierarchy_unsealed_stats
    ON ((tail_seq > sealed_through_seq))
    FROM harness_thread_hierarchy;

CREATE INDEX CONCURRENTLY IF NOT EXISTS harness_thread_hierarchy_unpruned_idx
    ON harness_thread_hierarchy (thread_uuid)
    WHERE (pruned_through_seq < LEAST(sealed_through_seq, compacted_through_seq)) IS TRUE;

CREATE STATISTICS IF NOT EXISTS harness_thread_hierarchy_unpruned_stats
    ON ((pruned_through_seq < LEAST(sealed_through_seq, compacted_through_seq)))
    FROM harness_thread_hierarchy;

ANALYZE harness_thread_hierarchy;

-- +goose Down
DROP STATISTICS IF EXISTS harness_thread_hierarchy_unpruned_stats;
DROP INDEX CONCURRENTLY IF EXISTS harness_thread_hierarchy_unpruned_idx;
DROP STATISTICS IF EXISTS harness_thread_hierarchy_unsealed_stats;
DROP INDEX CONCURRENTLY IF EXISTS harness_thread_hierarchy_unsealed_idx;
