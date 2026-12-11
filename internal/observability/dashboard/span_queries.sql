{{define "turns"}}complete AS (
  SELECT oma_segment_id AS sid,
    service_oma_session_id AS session_id,
    CAST(service_oma_agent_version AS BIGINT) AS agent_version,
    CAST(oma_turn AS BIGINT) AS turn,
    CAST(end_time / 1000000 AS BIGINT) AS ended_at,
    CAST(duration AS DOUBLE) / 1000.0 AS duration_ms,
    CASE WHEN oma_session_turn_stop_reason != '' THEN oma_session_turn_stop_reason WHEN span_status = 'ERROR' THEN 'error' ELSE 'end_turn' END AS reason,
    error_type AS error_code,
    (oma_thread_child = 'true') AS child
  {{.Source}} AND operation_name = 'oma.session.turn' AND CAST(oma_turn AS BIGINT) > 0 AND oma_turn_segment_kind != 'pause' AND CAST(end_time / 1000000 AS BIGINT) >= {{.From}}
){{end}}

{{define "requests"}}requests AS (
  SELECT oma_segment_id AS sid,
    service_oma_session_id AS session_id,
    span_id,
    CAST(end_time / 1000000 AS BIGINT) AS ended_at,
    gen_ai_request_model AS model,
    CASE WHEN oma_model_request_status != '' THEN oma_model_request_status WHEN span_status = 'ERROR' THEN 'error' WHEN span_status = 'UNSET' THEN 'interrupted' ELSE 'ok' END AS status,
    error_type AS error_code,
    CAST(oma_turn AS BIGINT) AS turn,
    CAST(oma_step AS BIGINT) AS step,
    (oma_thread_child = 'true') AS child,
    COALESCE(CAST(gen_ai_usage_input_tokens AS BIGINT), 0) AS input_tokens,
    COALESCE(CAST(gen_ai_usage_output_tokens AS BIGINT), 0) AS output_tokens,
    COALESCE(CAST(gen_ai_usage_cache_read_input_tokens AS BIGINT), 0) AS cache_read_tokens,
    COALESCE(CAST(gen_ai_usage_cache_creation_input_tokens AS BIGINT), 0) AS cache_write_tokens,
    COALESCE(CAST(gen_ai_usage_reasoning_output_tokens AS BIGINT), 0) AS reasoning_tokens,
    CAST(duration AS DOUBLE) / 1000.0 AS duration_ms,
    CASE WHEN CAST(oma_model_request_ttft_ms AS BIGINT) >= 0 THEN CAST(oma_model_request_ttft_ms AS DOUBLE) END AS ttft_ms
  {{.Source}} AND operation_name = 'oma.model_request' AND CAST(end_time / 1000000 AS BIGINT) >= {{.From}}{{if .Model}} AND gen_ai_request_model = {{q .Model}}{{end}}
), timed AS (
  SELECT sid, session_id, ended_at, model, status, error_code, child, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
    input_tokens + output_tokens + cache_read_tokens + cache_write_tokens AS tokens,
    duration_ms,
    ttft_ms,
    CASE WHEN turn > 0 AND step > 0 THEN concat(sid, ':', CAST(turn AS VARCHAR), ':', CAST(step AS VARCHAR)) ELSE concat(sid, '#', span_id) END AS attempt_key
  FROM requests
){{end}}

{{define "calls"}}done AS (
  SELECT CASE WHEN oma_tool_raw_name != '' THEN oma_tool_raw_name ELSE gen_ai_tool_name END AS name,
    CASE WHEN oma_mcp_server_name != '' THEN oma_mcp_server_name WHEN starts_with(oma_tool_raw_name, 'mcp__') THEN split_part(oma_tool_raw_name, '__', 2) ELSE '' END AS server,
    CAST(end_time / 1000000 AS BIGINT) AS ended_at,
    CAST(duration AS DOUBLE) / 1000.0 AS duration_ms,
    CASE WHEN oma_tool_is_error = 'true' THEN 1 ELSE 0 END AS failed,
    error_type AS error_code
  {{.Source}} AND gen_ai_operation_name = 'execute_tool' AND (oma_tool_raw_name != '' OR gen_ai_tool_name != '') AND CAST(end_time / 1000000 AS BIGINT) >= {{.From}}{{if .Tool}} AND CASE WHEN oma_tool_raw_name != '' THEN oma_tool_raw_name ELSE gen_ai_tool_name END = {{q .Tool}}{{end}}
){{end}}

{{define "sessions_summary"}}SELECT
  COUNT(DISTINCT CASE WHEN CAST(end_time / 1000000 AS BIGINT) >= {{.Start}} THEN service_oma_session_id END) AS active_sessions,
  COUNT(DISTINCT CASE WHEN CAST(end_time / 1000000 AS BIGINT) < {{.Start}} THEN service_oma_session_id END) AS active_sessions_previous
{{.Source}} AND service_oma_session_id != ''
{{end}}

{{define "turns_summary"}}WITH {{template "turns" .}}
SELECT
  COALESCE(SUM(CASE WHEN ended_at >= {{.Start}} THEN 1 ELSE 0 END), 0) AS interactions,
  COALESCE(SUM(CASE WHEN ended_at < {{.Start}} THEN 1 ELSE 0 END), 0) AS interactions_previous,
  approx_percentile_cont(CASE WHEN ended_at >= {{.Start}} THEN duration_ms END, 0.5) AS duration_p50,
  approx_percentile_cont(CASE WHEN ended_at < {{.Start}} THEN duration_ms END, 0.5) AS duration_p50_previous,
  approx_percentile_cont(CASE WHEN ended_at >= {{.Start}} THEN duration_ms END, 0.95) AS duration_p95
FROM complete WHERE NOT child
{{end}}

{{define "requests_summary"}}WITH {{template "requests" .}}, current_requests AS (
  SELECT * FROM timed WHERE ended_at >= {{.Start}}
), previous_requests AS (
  SELECT * FROM timed WHERE ended_at < {{.Start}}
), current_stats AS (
  SELECT COUNT(*) AS requests,
    SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) * 100.0 / NULLIF(COUNT(*), 0) AS failure_rate,
    (COUNT(*) - COUNT(DISTINCT attempt_key)) * 100.0 / NULLIF(COUNT(*), 0) AS retry_rate,
    approx_percentile_cont(duration_ms, 0.5) AS duration_p50,
    approx_percentile_cont(duration_ms, 0.95) AS duration_p95,
    AVG(CASE WHEN status = 'ok' THEN ttft_ms END) AS ttft_avg,
    approx_percentile_cont(CASE WHEN status = 'ok' THEN ttft_ms END, 0.95) AS ttft_p95,
    COALESCE(SUM(tokens), 0) AS tokens,
    SUM(cache_read_tokens) * 100.0 / NULLIF(SUM(input_tokens + cache_read_tokens + cache_write_tokens), 0) AS cache_hit_rate
  FROM current_requests
), previous_stats AS (
  SELECT COUNT(*) AS requests_previous,
    SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) * 100.0 / NULLIF(COUNT(*), 0) AS failure_rate_previous,
    (COUNT(*) - COUNT(DISTINCT attempt_key)) * 100.0 / NULLIF(COUNT(*), 0) AS retry_rate_previous,
    approx_percentile_cont(duration_ms, 0.5) AS duration_p50_previous,
    AVG(CASE WHEN status = 'ok' THEN ttft_ms END) AS ttft_avg_previous,
    COALESCE(SUM(tokens), 0) AS tokens_previous,
    SUM(cache_read_tokens) * 100.0 / NULLIF(SUM(input_tokens + cache_read_tokens + cache_write_tokens), 0) AS cache_hit_rate_previous
  FROM previous_requests
)
SELECT * FROM current_stats CROSS JOIN previous_stats
{{end}}

{{define "turns_per_session"}}WITH {{template "turns" .}}, per_session AS (
  SELECT session_id, CAST(COUNT(*) AS DOUBLE) AS turns FROM complete WHERE NOT child GROUP BY session_id
)
SELECT approx_percentile_cont(turns, 0.5) AS p50, approx_percentile_cont(turns, 0.9) AS p90, approx_percentile_cont(turns, 0.95) AS p95 FROM per_session
{{end}}

{{define "tokens_per_session"}}WITH {{template "requests" .}}, per_session AS (
  SELECT session_id, CAST(SUM(tokens) AS DOUBLE) AS tokens FROM timed GROUP BY session_id
)
SELECT approx_percentile_cont(tokens, 0.5) AS p50, approx_percentile_cont(tokens, 0.9) AS p90, approx_percentile_cont(tokens, 0.95) AS p95 FROM per_session
{{end}}

{{define "session_trend"}}SELECT (CAST(end_time / 1000000 AS BIGINT) / {{.Interval}}) * {{.Interval}} AS bucket_start, 'sessions' AS series, CAST(COUNT(DISTINCT service_oma_session_id) AS DOUBLE) AS value
{{.Source}} AND service_oma_session_id != ''
GROUP BY (CAST(end_time / 1000000 AS BIGINT) / {{.Interval}}) * {{.Interval}}
{{end}}

{{define "request_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, CASE WHEN status = 'error' THEN 'failed' ELSE 'succeeded' END AS series, CAST(COUNT(*) AS DOUBLE) AS value
FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, CASE WHEN status = 'error' THEN 'failed' ELSE 'succeeded' END
{{end}}

{{define "token_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'input' AS series, CAST(SUM(input_tokens) AS DOUBLE) AS value FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
UNION ALL
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'output' AS series, CAST(SUM(output_tokens) AS DOUBLE) AS value FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
UNION ALL
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'cache_read' AS series, CAST(SUM(cache_read_tokens) AS DOUBLE) AS value FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
UNION ALL
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'cache_write' AS series, CAST(SUM(cache_write_tokens) AS DOUBLE) AS value FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
{{end}}

{{define "turn_duration_trend"}}WITH {{template "turns" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'p50' AS series, approx_percentile_cont(duration_ms, 0.5) AS value FROM complete WHERE NOT child GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
UNION ALL
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'p95' AS series, approx_percentile_cont(duration_ms, 0.95) AS value FROM complete WHERE NOT child GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
{{end}}

{{define "model_tokens"}}WITH {{template "requests" .}}
SELECT model AS name, CAST(SUM(tokens) AS DOUBLE) AS value FROM timed WHERE model != '' GROUP BY model ORDER BY value DESC LIMIT 20
{{end}}

{{define "tool_top"}}WITH {{template "calls" .}}
SELECT name, CAST(COUNT(*) AS DOUBLE) AS value FROM done GROUP BY name ORDER BY value DESC LIMIT 10
{{end}}

{{define "end_reasons"}}WITH {{template "turns" .}}
SELECT reason AS name, CAST(COUNT(*) AS DOUBLE) AS value FROM complete WHERE NOT child AND reason IS NOT NULL AND reason != '' GROUP BY reason ORDER BY value DESC
{{end}}

{{define "versions"}}WITH {{template "turns" .}}
SELECT agent_version AS version, CAST(COUNT(*) AS DOUBLE) AS interactions, CAST(SUM(CASE WHEN reason = 'error' THEN 1 ELSE 0 END) AS DOUBLE) AS errors,
  approx_percentile_cont(duration_ms, 0.5) AS p50_ms, approx_percentile_cont(duration_ms, 0.95) AS p95_ms
FROM complete WHERE NOT child GROUP BY agent_version ORDER BY version DESC LIMIT 20
{{end}}

{{define "model_names"}}SELECT DISTINCT gen_ai_request_model AS name {{.Source}} AND operation_name = 'oma.model_request' AND gen_ai_request_model != '' ORDER BY name LIMIT 50
{{end}}

{{define "tokens_per_request_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'tokens' AS series, AVG(CAST(tokens AS DOUBLE)) AS value FROM timed GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
{{end}}

{{define "model_request_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, model AS series, CAST(COUNT(*) AS DOUBLE) AS value FROM timed WHERE model != '' GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, model
{{end}}

{{define "model_latency_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'p50' AS series, approx_percentile_cont(duration_ms, 0.5) AS value FROM timed WHERE duration_ms IS NOT NULL GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
UNION ALL
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, 'p95' AS series, approx_percentile_cont(duration_ms, 0.95) AS value FROM timed WHERE duration_ms IS NOT NULL GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}
{{end}}

{{define "model_error_trend"}}WITH {{template "requests" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END AS series, CAST(COUNT(*) AS DOUBLE) AS value
FROM timed WHERE status = 'error' GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END
{{end}}

{{define "model_table"}}WITH {{template "requests" .}}
SELECT model, CAST(COUNT(*) AS DOUBLE) AS requests,
  CAST(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) AS DOUBLE) AS failures,
  SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) * 100.0 / NULLIF(COUNT(*), 0) AS failure_rate,
  CAST(COUNT(*) - COUNT(DISTINCT attempt_key) AS DOUBLE) AS retries,
  CAST(SUM(input_tokens) AS DOUBLE) AS input_tokens, CAST(SUM(output_tokens) AS DOUBLE) AS output_tokens,
  CAST(SUM(cache_read_tokens) AS DOUBLE) AS cache_read_tokens, CAST(SUM(cache_write_tokens) AS DOUBLE) AS cache_write_tokens,
  CAST(SUM(reasoning_tokens) AS DOUBLE) AS reasoning_tokens, CAST(SUM(tokens) AS DOUBLE) AS tokens,
  SUM(cache_read_tokens) * 100.0 / NULLIF(SUM(input_tokens + cache_read_tokens + cache_write_tokens), 0) AS cache_hit_rate,
  approx_percentile_cont(duration_ms, 0.5) AS p50_ms, approx_percentile_cont(duration_ms, 0.95) AS p95_ms, approx_percentile_cont(duration_ms, 0.99) AS p99_ms,
  approx_percentile_cont(CASE WHEN status = 'ok' THEN ttft_ms END, 0.5) AS ttft_p50_ms, approx_percentile_cont(CASE WHEN status = 'ok' THEN ttft_ms END, 0.95) AS ttft_p95_ms
FROM timed WHERE model != '' GROUP BY model ORDER BY requests DESC LIMIT 20
{{end}}

{{define "model_error_codes"}}WITH {{template "requests" .}}
SELECT CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END AS name, CAST(COUNT(*) AS DOUBLE) AS value
FROM timed WHERE status = 'error' GROUP BY CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END ORDER BY value DESC LIMIT 20
{{end}}

{{define "tool_names"}}SELECT DISTINCT CASE WHEN oma_tool_raw_name != '' THEN oma_tool_raw_name ELSE gen_ai_tool_name END AS name {{.Source}} AND gen_ai_operation_name = 'execute_tool' AND (oma_tool_raw_name != '' OR gen_ai_tool_name != '') ORDER BY name LIMIT 100
{{end}}

{{define "tools_summary"}}WITH {{template "calls" .}}, current_calls AS (
  SELECT * FROM done WHERE ended_at >= {{.Start}}
), previous_calls AS (
  SELECT * FROM done WHERE ended_at < {{.Start}}
), current_stats AS (
  SELECT COUNT(*) AS calls, COALESCE(SUM(failed), 0) AS errors, SUM(failed) * 100.0 / NULLIF(COUNT(*), 0) AS error_rate,
    AVG(duration_ms) AS duration_avg, approx_percentile_cont(duration_ms, 0.95) AS duration_p95, SUM(duration_ms) AS total_ms
  FROM current_calls
), previous_stats AS (
  SELECT COUNT(*) AS calls_previous, COALESCE(SUM(failed), 0) AS errors_previous, SUM(failed) * 100.0 / NULLIF(COUNT(*), 0) AS error_rate_previous,
    AVG(duration_ms) AS duration_avg_previous, SUM(duration_ms) AS total_ms_previous
  FROM previous_calls
)
SELECT * FROM current_stats CROSS JOIN previous_stats
{{end}}

{{define "tool_call_trend"}}WITH {{template "calls" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, name AS series, CAST(COUNT(*) AS DOUBLE) AS value FROM done GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, name
{{end}}

{{define "tool_latency_trend"}}WITH {{template "calls" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, name AS series, approx_percentile_cont(duration_ms, 0.95) AS value FROM done GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, name
{{end}}

{{define "tool_error_trend"}}WITH {{template "calls" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, name AS series, CAST(SUM(failed) AS DOUBLE) AS value FROM done GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, name
{{end}}

{{define "tool_error_codes"}}WITH {{template "calls" .}}
SELECT CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END AS name, CAST(COUNT(*) AS DOUBLE) AS value
FROM done WHERE failed = 1 GROUP BY CASE WHEN error_code = '' OR error_code IS NULL THEN 'unknown' ELSE error_code END ORDER BY value DESC LIMIT 20
{{end}}

{{define "tool_table"}}WITH {{template "calls" .}}, totals AS (
  SELECT SUM(duration_ms) AS all_ms FROM done
)
SELECT name AS tool, MAX(server) AS server,
  CAST(COUNT(*) AS DOUBLE) AS calls, CAST(SUM(failed) AS DOUBLE) AS errors, SUM(failed) * 100.0 / NULLIF(COUNT(*), 0) AS error_rate,
  AVG(duration_ms) AS avg_ms, approx_percentile_cont(duration_ms, 0.95) AS p95_ms, MAX(duration_ms) AS max_ms, SUM(duration_ms) AS total_ms,
  SUM(duration_ms) * 100.0 / NULLIF(MAX(totals.all_ms), 0) AS share
FROM done CROSS JOIN totals GROUP BY name ORDER BY calls DESC LIMIT 20
{{end}}

{{define "subagent_turn_trend"}}WITH {{template "turns" .}}
SELECT (ended_at / {{.Interval}}) * {{.Interval}} AS bucket_start, CASE WHEN reason = 'error' THEN 'failed' ELSE 'succeeded' END AS series, CAST(COUNT(*) AS DOUBLE) AS value
FROM complete WHERE child GROUP BY (ended_at / {{.Interval}}) * {{.Interval}}, CASE WHEN reason = 'error' THEN 'failed' ELSE 'succeeded' END
{{end}}

{{define "subagent_threads"}}WITH {{template "turns" .}}, {{template "requests" .}}, thread_turns AS (
  SELECT sid, COUNT(*) AS turns, SUM(CASE WHEN reason = 'error' THEN 1 ELSE 0 END) AS failures, SUM(duration_ms) AS total_ms, MAX(duration_ms) AS max_ms
  FROM complete WHERE child GROUP BY sid
), thread_tokens AS (
  SELECT sid, SUM(tokens) AS tokens FROM timed WHERE child GROUP BY sid
)
SELECT thread_turns.sid AS thread_id, thread_turns.turns, thread_turns.failures, thread_turns.total_ms, thread_turns.max_ms, COALESCE(thread_tokens.tokens, 0) AS tokens
FROM thread_turns LEFT JOIN thread_tokens ON thread_turns.sid = thread_tokens.sid ORDER BY thread_turns.turns DESC LIMIT 500
{{end}}
