WITH clients AS MATERIALIZED (
 SELECT pid,state,wait_event_type,wait_event,xact_start,CASE
 WHEN query ILIKE '%UPDATE harness_turns SET published_at%' THEN 'mark_published'
 WHEN query ILIKE '%FROM harness_turns t JOIN sessions%' THEN 'outbox_list'
 WHEN query ILIKE '%harness_turns%' AND query ILIKE '%FOR UPDATE%' THEN 'turn_lock'
 WHEN query ILIKE '%UPDATE harness_turns%SET state%' THEN 'turn_state'
 WHEN query ILIKE '%UPDATE harness_turns%' THEN 'turn_update'
 WHEN query ILIKE '%harness_turns%' THEN 'other_turn'
 WHEN query ILIKE '%harness_thread_state%' THEN 'thread'
 WHEN query ILIKE '%code_sessions%' THEN 'code_session'
 WHEN query ILIKE '%session_events%' THEN 'event'
 WHEN query ILIKE '%sessions%' THEN 'session'
 WHEN query ILIKE 'commit%' THEN 'commit'
 ELSE 'other' END AS kind
 FROM pg_stat_activity WHERE datname=current_database() AND backend_type='client backend' AND pid<>pg_backend_pid()
), totals AS (
 SELECT kind,count(*) AS active,count(*) FILTER (WHERE wait_event_type='Lock') AS waiting
 FROM clients WHERE state='active' GROUP BY 1
), waits AS MATERIALIZED (
 SELECT pid,kind,pg_blocking_pids(pid) AS blockers FROM clients WHERE wait_event_type='Lock'
), edges AS (
 SELECT w.pid,w.kind,b.pid AS blocker,b.kind AS statement,b.state,b.wait_event_type AS wait,b.wait_event AS event,
 round(extract(epoch FROM (statement_timestamp()-b.xact_start))*1000) AS tx_ms,
 bw.blockers IS NULL AS terminal
 FROM waits w CROSS JOIN LATERAL unnest(w.blockers) x(id)
 JOIN clients b ON b.pid=x.id LEFT JOIN waits bw ON bw.pid=b.pid
)
SELECT json_build_object('at',clock_timestamp(),'counts',coalesce((SELECT jsonb_agg(t) FROM totals t),'[]'::jsonb),'edges',coalesce((SELECT jsonb_agg(e) FROM edges e),'[]'::jsonb))
\watch 0.25
