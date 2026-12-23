-- +goose Up
ALTER TABLE sessions
    ADD COLUMN activity_active_threads integer NOT NULL DEFAULT 0,
    ADD COLUMN activity_union_micros bigint NOT NULL DEFAULT 0,
    ADD COLUMN activity_sum_micros bigint NOT NULL DEFAULT 0,
    ADD COLUMN activity_last_at timestamptz,
    ADD COLUMN runtime_running_since timestamptz;

WITH snapshot AS (
    SELECT NOW() AS as_of
),
scoped AS (
    SELECT
        e.id,
        e.workspace_uuid,
        e.session_uuid,
        e.thread_external_id AS thread_id,
        e.event_type,
        e.processed_at,
        t.status AS thread_status,
        t.updated_at AS thread_updated_at,
        t.deleted_at AS thread_deleted_at,
        s.status AS session_status,
        s.updated_at AS session_updated_at,
        s.deleted_at AS session_deleted_at,
        snap.as_of
    FROM session_events e
    JOIN session_threads t
      ON t.workspace_uuid = e.workspace_uuid
     AND t.session_uuid = e.session_uuid
     AND t.external_id = e.thread_external_id
    JOIN sessions s
      ON s.workspace_uuid = e.workspace_uuid
     AND s.uuid = e.session_uuid
    CROSS JOIN snapshot snap
    WHERE e.deleted_at IS NULL
      AND e.processed_at IS NOT NULL
      AND e.event_type IN (
          'session.thread_status_running',
          'session.thread_status_idle',
          'session.thread_status_rescheduled',
          'session.thread_status_terminated'
      )
      AND e.payload->>'session_thread_id' = e.thread_external_id
),
transitions AS (
    SELECT
        *,
        LEAD(processed_at) OVER (PARTITION BY workspace_uuid, session_uuid, thread_id ORDER BY id) AS next_at,
        ROW_NUMBER() OVER (PARTITION BY workspace_uuid, session_uuid, thread_id ORDER BY id DESC) AS rn_desc
    FROM scoped
),
spans AS (
    SELECT
        workspace_uuid,
        session_uuid,
        thread_id,
        processed_at AS started_at,
        LEAST(
            as_of,
            GREATEST(
                processed_at,
                LEAST(
                    COALESCE(next_at, as_of),
                    COALESCE(session_deleted_at, as_of),
                    CASE WHEN session_status = 'terminated' THEN session_updated_at ELSE as_of END,
                    COALESCE(thread_deleted_at, as_of),
                    CASE WHEN thread_status <> 'running' THEN thread_updated_at ELSE as_of END
                )
            )
        ) AS finished_at,
        (
            rn_desc = 1
            AND next_at IS NULL
            AND thread_status = 'running'
            AND thread_deleted_at IS NULL
            AND session_deleted_at IS NULL
            AND session_status <> 'terminated'
            AND processed_at <= as_of
        ) AS is_open
    FROM transitions
    WHERE event_type = 'session.thread_status_running'
      AND processed_at <= as_of
),
thread_agg AS (
    SELECT
        workspace_uuid,
        session_uuid,
        thread_id,
        COALESCE(SUM(
            CASE
                WHEN NOT is_open AND finished_at > started_at
                THEN GREATEST(ROUND(EXTRACT(EPOCH FROM (finished_at - started_at)) * 1000000)::bigint, 0)
                ELSE 0
            END
        ), 0) AS closed_micros,
        MAX(started_at) FILTER (WHERE is_open) AS running_since
    FROM spans
    GROUP BY workspace_uuid, session_uuid, thread_id
)
UPDATE session_threads t
SET activity_closed_micros = ta.closed_micros,
    activity_running_since = ta.running_since
FROM thread_agg ta
WHERE t.workspace_uuid = ta.workspace_uuid
  AND t.session_uuid = ta.session_uuid
  AND t.external_id = ta.thread_id;

UPDATE session_threads t
SET activity_running_since = NULL
FROM sessions s
WHERE s.workspace_uuid = t.workspace_uuid
  AND s.uuid = t.session_uuid
  AND t.activity_running_since IS NOT NULL
  AND (t.status <> 'running' OR t.deleted_at IS NOT NULL OR s.status = 'terminated' OR s.deleted_at IS NOT NULL);

WITH snapshot AS (
    SELECT NOW() AS as_of
),
scoped AS (
    SELECT
        e.id,
        e.workspace_uuid,
        e.session_uuid,
        e.thread_external_id AS thread_id,
        e.event_type,
        e.processed_at,
        t.status AS thread_status,
        t.updated_at AS thread_updated_at,
        t.deleted_at AS thread_deleted_at,
        s.status AS session_status,
        s.updated_at AS session_updated_at,
        s.deleted_at AS session_deleted_at,
        snap.as_of
    FROM session_events e
    JOIN session_threads t
      ON t.workspace_uuid = e.workspace_uuid
     AND t.session_uuid = e.session_uuid
     AND t.external_id = e.thread_external_id
    JOIN sessions s
      ON s.workspace_uuid = e.workspace_uuid
     AND s.uuid = e.session_uuid
    CROSS JOIN snapshot snap
    WHERE e.deleted_at IS NULL
      AND e.processed_at IS NOT NULL
      AND e.event_type IN (
          'session.thread_status_running',
          'session.thread_status_idle',
          'session.thread_status_rescheduled',
          'session.thread_status_terminated'
      )
      AND e.payload->>'session_thread_id' = e.thread_external_id
),
transitions AS (
    SELECT
        *,
        LEAD(processed_at) OVER (PARTITION BY workspace_uuid, session_uuid, thread_id ORDER BY id) AS next_at
    FROM scoped
),
spans AS (
    SELECT
        workspace_uuid,
        session_uuid,
        processed_at AS started_at,
        LEAST(
            as_of,
            GREATEST(
                processed_at,
                LEAST(
                    COALESCE(next_at, as_of),
                    COALESCE(session_deleted_at, as_of),
                    CASE WHEN session_status = 'terminated' THEN session_updated_at ELSE as_of END,
                    COALESCE(thread_deleted_at, as_of),
                    CASE WHEN thread_status <> 'running' THEN thread_updated_at ELSE as_of END
                )
            )
        ) AS finished_at
    FROM transitions
    WHERE event_type = 'session.thread_status_running'
      AND processed_at <= as_of
),
session_spans AS (
    SELECT
        workspace_uuid,
        session_uuid,
        range_agg(tstzrange(started_at, finished_at, '[)')) AS periods,
        COALESCE(SUM(GREATEST(ROUND(EXTRACT(EPOCH FROM (finished_at - started_at)) * 1000000)::bigint, 0)), 0) AS sum_micros
    FROM spans
    GROUP BY workspace_uuid, session_uuid
),
session_union AS (
    SELECT
        ss.workspace_uuid,
        ss.session_uuid,
        COALESCE((
            SELECT SUM(GREATEST(ROUND(EXTRACT(EPOCH FROM (upper(p) - lower(p))) * 1000000)::bigint, 0))
            FROM unnest(ss.periods) AS p
        ), 0) AS union_micros,
        ss.sum_micros
    FROM session_spans ss
),
session_last AS (
    SELECT
        workspace_uuid,
        session_uuid,
        MAX(processed_at) AS max_processed_at
    FROM scoped
    GROUP BY workspace_uuid, session_uuid
),
session_active AS (
    SELECT
        t.workspace_uuid,
        t.session_uuid,
        COUNT(*) FILTER (
            WHERE t.activity_running_since IS NOT NULL
              AND t.status = 'running'
              AND t.deleted_at IS NULL
        )::integer AS active_threads
    FROM session_threads t
    JOIN sessions s
      ON s.workspace_uuid = t.workspace_uuid
     AND s.uuid = t.session_uuid
    WHERE s.deleted_at IS NULL
      AND s.status <> 'terminated'
    GROUP BY t.workspace_uuid, t.session_uuid
)
UPDATE sessions s
SET activity_active_threads = COALESCE(sa.active_threads, 0),
    activity_union_micros = COALESCE(su.union_micros, 0),
    activity_sum_micros = COALESCE(su.sum_micros, 0),
    activity_last_at = CASE
        WHEN COALESCE(sa.active_threads, 0) > 0 THEN GREATEST(snap.as_of, sl.max_processed_at)
        ELSE sl.max_processed_at
    END
FROM session_last sl
CROSS JOIN snapshot snap
LEFT JOIN session_union su
  ON su.workspace_uuid = sl.workspace_uuid
 AND su.session_uuid = sl.session_uuid
LEFT JOIN session_active sa
  ON sa.workspace_uuid = sl.workspace_uuid
 AND sa.session_uuid = sl.session_uuid
WHERE s.workspace_uuid = sl.workspace_uuid
  AND s.uuid = sl.session_uuid;

WITH latest_running AS (
    SELECT DISTINCT ON (e.workspace_uuid, e.session_uuid)
        e.workspace_uuid,
        e.session_uuid,
        e.processed_at
    FROM session_events e
    WHERE e.deleted_at IS NULL
      AND e.event_type = 'session.status_running'
      AND e.processed_at IS NOT NULL
    ORDER BY e.workspace_uuid, e.session_uuid, e.id DESC
)
UPDATE sessions s
SET runtime_running_since = lr.processed_at
FROM latest_running lr
WHERE s.workspace_uuid = lr.workspace_uuid
  AND s.uuid = lr.session_uuid
  AND s.status = 'running'
  AND s.deleted_at IS NULL;

UPDATE sessions
SET usage = usage - 'active_seconds'
WHERE usage ? 'active_seconds';

UPDATE session_threads
SET usage = usage - 'active_seconds'
WHERE usage ? 'active_seconds';

ALTER TABLE sessions
    ADD CONSTRAINT sessions_activity_active_threads_nonneg CHECK (activity_active_threads >= 0),
    ADD CONSTRAINT sessions_activity_union_micros_nonneg CHECK (activity_union_micros >= 0),
    ADD CONSTRAINT sessions_activity_sum_micros_nonneg CHECK (activity_sum_micros >= 0);

ALTER TABLE session_threads
    ADD CONSTRAINT session_threads_activity_closed_micros_nonneg CHECK (activity_closed_micros >= 0);

DROP TRIGGER IF EXISTS session_activity_session_change ON sessions;
DROP TRIGGER IF EXISTS session_activity_thread_change ON session_threads;
DROP TRIGGER IF EXISTS session_activity_event_change ON session_events;
DROP TRIGGER IF EXISTS session_activity_event_insert ON session_events;

DROP FUNCTION IF EXISTS maintain_session_activity_on_session_change();
DROP FUNCTION IF EXISTS maintain_session_activity_on_thread_change();
DROP FUNCTION IF EXISTS maintain_session_activity_on_event_change();
DROP FUNCTION IF EXISTS maintain_session_activity_on_event_insert();
DROP FUNCTION IF EXISTS oma_session_activity_projection(uuid, uuid, text, timestamptz, jsonb, jsonb);
DROP FUNCTION IF EXISTS oma_session_activity_from_threads(uuid, uuid, timestamptz, text, timestamptz);
DROP FUNCTION IF EXISTS oma_session_activity_metrics(uuid, uuid, text, timestamptz);
DROP TABLE IF EXISTS session_thread_activity_spans;

ALTER TABLE sessions
    DROP COLUMN IF EXISTS activity_dirty;

ALTER TABLE session_threads
    DROP COLUMN IF EXISTS activity_dirty,
    DROP COLUMN IF EXISTS activity_last_event_at;

-- +goose Down
ALTER TABLE session_threads
    ADD COLUMN activity_last_event_at timestamptz,
    ADD COLUMN activity_dirty boolean NOT NULL DEFAULT FALSE;

ALTER TABLE sessions
    ADD COLUMN activity_dirty boolean NOT NULL DEFAULT FALSE;

CREATE TABLE session_thread_activity_spans (
    id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL REFERENCES sessions(uuid) ON DELETE CASCADE,
    thread_uuid uuid NOT NULL,
    span tstzrange NOT NULL
);

CREATE INDEX idx_session_thread_activity_spans_session
    ON session_thread_activity_spans (workspace_uuid, session_uuid);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION oma_session_activity_metrics(activity_workspace uuid, activity_session uuid, activity_thread text, activity_as_of timestamptz)
RETURNS jsonb LANGUAGE sql STABLE AS $$
WITH scoped AS NOT MATERIALIZED (
 SELECT event.id, event.payload->>'session_thread_id' AS thread_id,
        event.event_type, event.processed_at,
        thread.status AS thread_status, thread.updated_at AS thread_updated_at,
        thread.archived_at, thread.deleted_at,
        session.status AS session_status, session.updated_at AS session_updated_at,
        session.deleted_at AS session_deleted_at
 FROM session_events AS event
 JOIN session_threads AS thread ON thread.workspace_uuid=event.workspace_uuid AND thread.session_uuid=event.session_uuid
      AND thread.external_id=event.thread_external_id
 JOIN sessions AS session ON session.uuid=event.session_uuid AND session.workspace_uuid=event.workspace_uuid
 WHERE event.workspace_uuid=activity_workspace AND event.session_uuid=activity_session
   AND event.deleted_at IS NULL
   AND event.event_type IN ('session.thread_status_running','session.thread_status_idle','session.thread_status_rescheduled','session.thread_status_terminated')
   AND event.payload->>'session_thread_id'=event.thread_external_id
), canonical AS (
 SELECT * FROM scoped WHERE activity_thread IS NULL
 UNION ALL
 SELECT * FROM scoped WHERE activity_thread IS NOT NULL AND thread_id=activity_thread
), transitions AS (
 SELECT *, lead(processed_at) OVER (PARTITION BY thread_id ORDER BY id) AS next_at
 FROM canonical
), spans AS (
 SELECT processed_at AS started_at,
        LEAST(activity_as_of, GREATEST(processed_at, LEAST(
          COALESCE(next_at,activity_as_of),
          COALESCE(session_deleted_at,activity_as_of),
          CASE WHEN session_status='terminated' THEN session_updated_at ELSE activity_as_of END,
          COALESCE(deleted_at,activity_as_of),
          CASE WHEN thread_status!='running' THEN thread_updated_at ELSE activity_as_of END))) AS finished_at
 FROM transitions
 WHERE event_type='session.thread_status_running' AND processed_at <= activity_as_of
), combined AS (
 SELECT range_agg(tstzrange(started_at,finished_at,'[)')) AS periods,
        COALESCE(sum(extract(epoch FROM finished_at-started_at)),0) AS summed
 FROM spans
), unified AS (
 SELECT COALESCE(sum(extract(epoch FROM upper(period)-lower(period))),0) AS elapsed
 FROM combined CROSS JOIN LATERAL unnest(periods) AS period
)
SELECT jsonb_build_object(
 'active_seconds', CAST(unified.elapsed AS double precision),
 'stats_active_seconds', CAST(combined.summed AS double precision)
)
FROM unified CROSS JOIN combined
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION oma_session_activity_from_threads(
    activity_workspace uuid,
    activity_session uuid,
    activity_as_of timestamptz,
    session_status text,
    session_deleted_at timestamptz
)
RETURNS jsonb LANGUAGE sql STABLE AS $$
SELECT oma_session_activity_metrics(activity_workspace, activity_session, NULL, activity_as_of)
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION oma_session_activity_projection(activity_workspace uuid, activity_session uuid, activity_thread text, activity_as_of timestamptz, activity_usage jsonb, activity_stats jsonb)
RETURNS jsonb LANGUAGE sql STABLE AS $$
WITH metrics AS MATERIALIZED (
 SELECT oma_session_activity_metrics(activity_workspace,activity_session,activity_thread,activity_as_of) AS value
)
SELECT jsonb_build_object(
 'usage',COALESCE(activity_usage,'{}') || jsonb_build_object('active_seconds',value->'active_seconds'),
 'stats',COALESCE(activity_stats,'{}') || jsonb_build_object('active_seconds',value->'stats_active_seconds'))
FROM metrics
$$;
-- +goose StatementEnd

ALTER TABLE session_threads
    DROP CONSTRAINT IF EXISTS session_threads_activity_closed_micros_nonneg;

ALTER TABLE sessions
    DROP CONSTRAINT IF EXISTS sessions_activity_sum_micros_nonneg,
    DROP CONSTRAINT IF EXISTS sessions_activity_union_micros_nonneg,
    DROP CONSTRAINT IF EXISTS sessions_activity_active_threads_nonneg,
    DROP COLUMN IF EXISTS runtime_running_since,
    DROP COLUMN IF EXISTS activity_last_at,
    DROP COLUMN IF EXISTS activity_sum_micros,
    DROP COLUMN IF EXISTS activity_union_micros,
    DROP COLUMN IF EXISTS activity_active_threads;
