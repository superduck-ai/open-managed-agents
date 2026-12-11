package observability

import (
	"cmp"
	"maps"
	"slices"
)

func mergeDashboardQueryRows(name string, limit int, logRows, spanRows []Row) []Row {
	switch name {
	case "sessions_summary":
		return mergeSummaryRows(logRows, spanRows, hasNonZeroSessionSummary, mergeSessionsSummaryRow)
	case "turns_summary":
		return mergeSummaryRows(logRows, spanRows, hasNonZeroTurnsSummary, mergeTurnsSummaryRow)
	case "requests_summary":
		return mergeSummaryRows(logRows, spanRows, hasNonZeroRequestsSummary, mergeRequestsSummaryRow)
	case "tools_summary":
		return mergeSummaryRows(logRows, spanRows, hasNonZeroToolsSummary, mergeToolsSummaryRow)
	case "turns_per_session", "tokens_per_session":
		return mergeSummaryRows(logRows, spanRows, hasAnyPercentile, mergePercentilesRow)
	case "session_trend", "request_trend", "token_trend", "model_request_trend", "model_error_trend", "tool_call_trend", "tool_error_trend", "subagent_turn_trend":
		return mergeSeriesRows(logRows, spanRows, false)
	case "turn_duration_trend", "model_latency_trend", "tool_latency_trend", "tokens_per_request_trend":
		return mergeSeriesRows(logRows, spanRows, true)
	case "model_tokens", "tool_top", "end_reasons", "model_error_codes", "tool_error_codes":
		return mergeBarRows(logRows, spanRows, limit)
	case "model_names", "tool_names":
		return mergeOptionRows(logRows, spanRows, limit)
	case "versions":
		return mergeVersionsRows(logRows, spanRows, limit)
	case "model_table":
		return mergeModelTableRows(logRows, spanRows, limit)
	case "tool_table":
		return mergeToolTableRows(logRows, spanRows, limit)
	case "subagent_threads":
		return mergeSubagentThreadRows(logRows, spanRows, limit)
	default:
		if len(logRows) == 0 {
			return spanRows
		}
		return logRows
	}
}

func mergeSummaryRows(logRows, spanRows []Row, nonZero func(Row) bool, combine func(Row, Row) Row) []Row {
	hasLog := len(logRows) > 0 && nonZero(logRows[0])
	hasSpan := len(spanRows) > 0 && nonZero(spanRows[0])
	if !hasLog {
		return spanRows
	}
	if !hasSpan {
		return logRows
	}
	return []Row{combine(logRows[0], spanRows[0])}
}

func hasNonZeroSessionSummary(row Row) bool {
	return numberOr(row["active_sessions"]) > 0 || numberOr(row["active_sessions_previous"]) > 0
}

func hasNonZeroTurnsSummary(row Row) bool {
	return numberOr(row["interactions"]) > 0 || numberOr(row["interactions_previous"]) > 0
}

func hasNonZeroRequestsSummary(row Row) bool {
	return numberOr(row["requests"]) > 0 || numberOr(row["requests_previous"]) > 0
}

func hasNonZeroToolsSummary(row Row) bool {
	return numberOr(row["calls"]) > 0 || numberOr(row["calls_previous"]) > 0
}

func hasAnyPercentile(row Row) bool {
	return number(row["p50"]) != nil || number(row["p90"]) != nil || number(row["p95"]) != nil
}

func mergeSessionsSummaryRow(left, right Row) Row {
	return Row{
		"active_sessions":          numberOr(left["active_sessions"]) + numberOr(right["active_sessions"]),
		"active_sessions_previous": numberOr(left["active_sessions_previous"]) + numberOr(right["active_sessions_previous"]),
	}
}

func mergeTurnsSummaryRow(left, right Row) Row {
	lCount, rCount := numberOr(left["interactions"]), numberOr(right["interactions"])
	lPrev, rPrev := numberOr(left["interactions_previous"]), numberOr(right["interactions_previous"])
	return Row{
		"interactions":          lCount + rCount,
		"interactions_previous": lPrev + rPrev,
		"duration_p50":          weightedNumber(number(left["duration_p50"]), lCount, number(right["duration_p50"]), rCount),
		"duration_p50_previous": weightedNumber(number(left["duration_p50_previous"]), lPrev, number(right["duration_p50_previous"]), rPrev),
		"duration_p95":          weightedNumber(number(left["duration_p95"]), lCount, number(right["duration_p95"]), rCount),
	}
}

func mergeRequestsSummaryRow(left, right Row) Row {
	lReqs, rReqs := numberOr(left["requests"]), numberOr(right["requests"])
	lPrev, rPrev := numberOr(left["requests_previous"]), numberOr(right["requests_previous"])
	lTok, rTok := numberOr(left["tokens"]), numberOr(right["tokens"])
	lPrevTok, rPrevTok := numberOr(left["tokens_previous"]), numberOr(right["tokens_previous"])
	return Row{
		"requests":                lReqs + rReqs,
		"requests_previous":       lPrev + rPrev,
		"failure_rate":            weightedNumber(number(left["failure_rate"]), lReqs, number(right["failure_rate"]), rReqs),
		"failure_rate_previous":   weightedNumber(number(left["failure_rate_previous"]), lPrev, number(right["failure_rate_previous"]), rPrev),
		"retry_rate":              weightedNumber(number(left["retry_rate"]), lReqs, number(right["retry_rate"]), rReqs),
		"retry_rate_previous":     weightedNumber(number(left["retry_rate_previous"]), lPrev, number(right["retry_rate_previous"]), rPrev),
		"duration_p50":            weightedNumber(number(left["duration_p50"]), lReqs, number(right["duration_p50"]), rReqs),
		"duration_p50_previous":   weightedNumber(number(left["duration_p50_previous"]), lPrev, number(right["duration_p50_previous"]), rPrev),
		"duration_p95":            weightedNumber(number(left["duration_p95"]), lReqs, number(right["duration_p95"]), rReqs),
		"ttft_avg":                weightedNumber(number(left["ttft_avg"]), lReqs, number(right["ttft_avg"]), rReqs),
		"ttft_avg_previous":       weightedNumber(number(left["ttft_avg_previous"]), lPrev, number(right["ttft_avg_previous"]), rPrev),
		"ttft_p95":                weightedNumber(number(left["ttft_p95"]), lReqs, number(right["ttft_p95"]), rReqs),
		"tokens":                  lTok + rTok,
		"tokens_previous":         lPrevTok + rPrevTok,
		"cache_hit_rate":          weightedNumber(number(left["cache_hit_rate"]), cmp.Or(lTok, lReqs), number(right["cache_hit_rate"]), cmp.Or(rTok, rReqs)),
		"cache_hit_rate_previous": weightedNumber(number(left["cache_hit_rate_previous"]), cmp.Or(lPrevTok, lPrev), number(right["cache_hit_rate_previous"]), cmp.Or(rPrevTok, rPrev)),
	}
}

func mergeToolsSummaryRow(left, right Row) Row {
	lCalls, rCalls := numberOr(left["calls"]), numberOr(right["calls"])
	lErrs, rErrs := numberOr(left["errors"]), numberOr(right["errors"])
	lTotalMs, rTotalMs := numberOr(left["total_ms"]), numberOr(right["total_ms"])
	lPrevCalls, rPrevCalls := numberOr(left["calls_previous"]), numberOr(right["calls_previous"])
	lPrevErrs, rPrevErrs := numberOr(left["errors_previous"]), numberOr(right["errors_previous"])
	lPrevTotalMs, rPrevTotalMs := numberOr(left["total_ms_previous"]), numberOr(right["total_ms_previous"])
	totalCalls := lCalls + rCalls
	totalPrevCalls := lPrevCalls + rPrevCalls
	return Row{
		"calls":                 totalCalls,
		"errors":                lErrs + rErrs,
		"error_rate":            percentOrNil(lErrs+rErrs, totalCalls),
		"duration_avg":          ratioOrNil(lTotalMs+rTotalMs, totalCalls),
		"duration_p95":          weightedNumber(number(left["duration_p95"]), lCalls, number(right["duration_p95"]), rCalls),
		"total_ms":              lTotalMs + rTotalMs,
		"calls_previous":        totalPrevCalls,
		"errors_previous":       lPrevErrs + rPrevErrs,
		"error_rate_previous":   percentOrNil(lPrevErrs+rPrevErrs, totalPrevCalls),
		"duration_avg_previous": ratioOrNil(lPrevTotalMs+rPrevTotalMs, totalPrevCalls),
		"total_ms_previous":     lPrevTotalMs + rPrevTotalMs,
	}
}

func mergePercentilesRow(left, right Row) Row {
	return Row{
		"p50": weightedNumber(number(left["p50"]), 1, number(right["p50"]), 1),
		"p90": weightedNumber(number(left["p90"]), 1, number(right["p90"]), 1),
		"p95": weightedNumber(number(left["p95"]), 1, number(right["p95"]), 1),
	}
}

func mergeSeriesRows(logRows, spanRows []Row, avg bool) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	type seriesKey struct {
		bucket int64
		series string
	}
	type accum struct {
		bucket int64
		series string
		sum    float64
		count  int
	}
	byKey := make(map[seriesKey]*accum, len(logRows)+len(spanRows))
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			bucket, value := number(row["bucket_start"]), number(row["value"])
			series := text(row["series"])
			if bucket == nil || value == nil || series == "" {
				continue
			}
			key := seriesKey{bucket: int64(*bucket), series: series}
			entry := byKey[key]
			if entry == nil {
				entry = &accum{bucket: key.bucket, series: series}
				byKey[key] = entry
			}
			entry.sum += *value
			entry.count++
		}
	}
	entries := slices.Collect(maps.Values(byKey))
	slices.SortFunc(entries, func(a, b *accum) int {
		return cmp.Or(cmp.Compare(a.bucket, b.bucket), cmp.Compare(a.series, b.series))
	})
	out := make([]Row, 0, len(entries))
	for _, entry := range entries {
		val := entry.sum
		if avg && entry.count > 1 {
			val /= float64(entry.count)
		}
		out = append(out, Row{"bucket_start": float64(entry.bucket), "series": entry.series, "value": val})
	}
	return out
}

func mergeBarRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	totals := make(map[string]float64, len(logRows)+len(spanRows))
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			if name := text(row["name"]); name != "" {
				totals[name] += numberOr(row["value"])
			}
		}
	}
	names := slices.Collect(maps.Keys(totals))
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(totals[b], totals[a]), cmp.Compare(a, b))
	})
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	out := make([]Row, 0, len(names))
	for _, name := range names {
		out = append(out, Row{"name": name, "value": totals[name]})
	}
	return out
}

func mergeOptionRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	seen := make(map[string]struct{}, len(logRows)+len(spanRows))
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			if name := text(row["name"]); name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	names := slices.Sorted(maps.Keys(seen))
	if limit > 0 && len(names) > limit {
		names = names[:limit]
	}
	out := make([]Row, 0, len(names))
	for _, name := range names {
		out = append(out, Row{"name": name})
	}
	return out
}

func mergeVersionsRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	type entry struct {
		version      int64
		interactions float64
		errors       float64
		p50Ms        *float64
		p95Ms        *float64
	}
	byVer := map[int64]*entry{}
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			verNum := number(row["version"])
			if verNum == nil {
				continue
			}
			ver := int64(*verNum)
			inter := numberOr(row["interactions"])
			errs := numberOr(row["errors"])
			cur := byVer[ver]
			if cur == nil {
				byVer[ver] = &entry{
					version:      ver,
					interactions: inter,
					errors:       errs,
					p50Ms:        number(row["p50_ms"]),
					p95Ms:        number(row["p95_ms"]),
				}
				continue
			}
			cur.p50Ms = weightedNumberPtr(cur.p50Ms, cur.interactions, number(row["p50_ms"]), inter)
			cur.p95Ms = weightedNumberPtr(cur.p95Ms, cur.interactions, number(row["p95_ms"]), inter)
			cur.interactions += inter
			cur.errors += errs
		}
	}
	entries := slices.Collect(maps.Values(byVer))
	slices.SortFunc(entries, func(a, b *entry) int {
		return cmp.Compare(b.version, a.version)
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]Row, 0, len(entries))
	for _, item := range entries {
		out = append(out, Row{
			"version":      float64(item.version),
			"interactions": item.interactions,
			"errors":       item.errors,
			"p50_ms":       derefNumberOrNil(item.p50Ms),
			"p95_ms":       derefNumberOrNil(item.p95Ms),
		})
	}
	return out
}

func mergeModelTableRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	type entry struct {
		model                                                                string
		requests, failures, retries                                          float64
		inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, reason float64
		tokens                                                               float64
		p50Ms, p95Ms, p99Ms, ttftP50Ms, ttftP95Ms                            *float64
	}
	byModel := map[string]*entry{}
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			model := text(row["model"])
			if model == "" {
				continue
			}
			reqs := numberOr(row["requests"])
			cur := byModel[model]
			if cur == nil {
				byModel[model] = &entry{
					model:            model,
					requests:         reqs,
					failures:         numberOr(row["failures"]),
					retries:          numberOr(row["retries"]),
					inputTokens:      numberOr(row["input_tokens"]),
					outputTokens:     numberOr(row["output_tokens"]),
					cacheReadTokens:  numberOr(row["cache_read_tokens"]),
					cacheWriteTokens: numberOr(row["cache_write_tokens"]),
					reason:           numberOr(row["reasoning_tokens"]),
					tokens:           numberOr(row["tokens"]),
					p50Ms:            number(row["p50_ms"]),
					p95Ms:            number(row["p95_ms"]),
					p99Ms:            number(row["p99_ms"]),
					ttftP50Ms:        number(row["ttft_p50_ms"]),
					ttftP95Ms:        number(row["ttft_p95_ms"]),
				}
				continue
			}
			cur.p50Ms = weightedNumberPtr(cur.p50Ms, cur.requests, number(row["p50_ms"]), reqs)
			cur.p95Ms = weightedNumberPtr(cur.p95Ms, cur.requests, number(row["p95_ms"]), reqs)
			cur.p99Ms = weightedNumberPtr(cur.p99Ms, cur.requests, number(row["p99_ms"]), reqs)
			cur.ttftP50Ms = weightedNumberPtr(cur.ttftP50Ms, cur.requests, number(row["ttft_p50_ms"]), reqs)
			cur.ttftP95Ms = weightedNumberPtr(cur.ttftP95Ms, cur.requests, number(row["ttft_p95_ms"]), reqs)
			cur.requests += reqs
			cur.failures += numberOr(row["failures"])
			cur.retries += numberOr(row["retries"])
			cur.inputTokens += numberOr(row["input_tokens"])
			cur.outputTokens += numberOr(row["output_tokens"])
			cur.cacheReadTokens += numberOr(row["cache_read_tokens"])
			cur.cacheWriteTokens += numberOr(row["cache_write_tokens"])
			cur.reason += numberOr(row["reasoning_tokens"])
			cur.tokens += numberOr(row["tokens"])
		}
	}
	entries := slices.Collect(maps.Values(byModel))
	slices.SortFunc(entries, func(a, b *entry) int {
		return cmp.Or(cmp.Compare(b.requests, a.requests), cmp.Compare(a.model, b.model))
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]Row, 0, len(entries))
	for _, item := range entries {
		cacheDenom := item.inputTokens + item.cacheReadTokens + item.cacheWriteTokens
		out = append(out, Row{
			"model":              item.model,
			"requests":           item.requests,
			"failures":           item.failures,
			"failure_rate":       percentOrNil(item.failures, item.requests),
			"retries":            item.retries,
			"input_tokens":       item.inputTokens,
			"output_tokens":      item.outputTokens,
			"cache_read_tokens":  item.cacheReadTokens,
			"cache_write_tokens": item.cacheWriteTokens,
			"reasoning_tokens":   item.reason,
			"tokens":             item.tokens,
			"cache_hit_rate":     percentOrNil(item.cacheReadTokens, cacheDenom),
			"p50_ms":             derefNumberOrNil(item.p50Ms),
			"p95_ms":             derefNumberOrNil(item.p95Ms),
			"p99_ms":             derefNumberOrNil(item.p99Ms),
			"ttft_p50_ms":        derefNumberOrNil(item.ttftP50Ms),
			"ttft_p95_ms":        derefNumberOrNil(item.ttftP95Ms),
		})
	}
	return out
}

func mergeToolTableRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	type entry struct {
		tool, server   string
		calls, errors  float64
		maxMs, totalMs float64
		p95Ms          *float64
	}
	byTool := map[string]*entry{}
	var allMs float64
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			name := text(row["tool"])
			if name == "" {
				continue
			}
			calls := numberOr(row["calls"])
			totalMs := numberOr(row["total_ms"])
			allMs += totalMs
			cur := byTool[name]
			if cur == nil {
				byTool[name] = &entry{
					tool:    name,
					server:  text(row["server"]),
					calls:   calls,
					errors:  numberOr(row["errors"]),
					maxMs:   numberOr(row["max_ms"]),
					totalMs: totalMs,
					p95Ms:   number(row["p95_ms"]),
				}
				continue
			}
			if cur.server == "" {
				cur.server = text(row["server"])
			}
			cur.p95Ms = weightedNumberPtr(cur.p95Ms, cur.calls, number(row["p95_ms"]), calls)
			cur.calls += calls
			cur.errors += numberOr(row["errors"])
			cur.maxMs = max(cur.maxMs, numberOr(row["max_ms"]))
			cur.totalMs += totalMs
		}
	}
	entries := slices.Collect(maps.Values(byTool))
	slices.SortFunc(entries, func(a, b *entry) int {
		return cmp.Or(cmp.Compare(b.calls, a.calls), cmp.Compare(a.tool, b.tool))
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]Row, 0, len(entries))
	for _, item := range entries {
		out = append(out, Row{
			"tool":       item.tool,
			"server":     item.server,
			"calls":      item.calls,
			"errors":     item.errors,
			"error_rate": percentOrNil(item.errors, item.calls),
			"avg_ms":     ratioOrNil(item.totalMs, item.calls),
			"p95_ms":     derefNumberOrNil(item.p95Ms),
			"max_ms":     item.maxMs,
			"total_ms":   item.totalMs,
			"share":      percentOrNil(item.totalMs, allMs),
		})
	}
	return out
}

func mergeSubagentThreadRows(logRows, spanRows []Row, limit int) []Row {
	if len(logRows) == 0 {
		return spanRows
	}
	if len(spanRows) == 0 {
		return logRows
	}
	type entry struct {
		threadID                        string
		turns, failures, totalMs, maxMs float64
		tokens                          float64
	}
	byThread := map[string]*entry{}
	for _, list := range [][]Row{logRows, spanRows} {
		for _, row := range list {
			id := text(row["thread_id"])
			if id == "" {
				continue
			}
			cur := byThread[id]
			if cur == nil {
				byThread[id] = &entry{
					threadID: id,
					turns:    numberOr(row["turns"]),
					failures: numberOr(row["failures"]),
					totalMs:  numberOr(row["total_ms"]),
					maxMs:    numberOr(row["max_ms"]),
					tokens:   numberOr(row["tokens"]),
				}
				continue
			}
			cur.turns += numberOr(row["turns"])
			cur.failures += numberOr(row["failures"])
			cur.totalMs += numberOr(row["total_ms"])
			cur.maxMs = max(cur.maxMs, numberOr(row["max_ms"]))
			cur.tokens += numberOr(row["tokens"])
		}
	}
	entries := slices.Collect(maps.Values(byThread))
	slices.SortFunc(entries, func(a, b *entry) int {
		return cmp.Or(cmp.Compare(b.turns, a.turns), cmp.Compare(a.threadID, b.threadID))
	})
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]Row, 0, len(entries))
	for _, item := range entries {
		out = append(out, Row{
			"thread_id": item.threadID,
			"turns":     item.turns,
			"failures":  item.failures,
			"total_ms":  item.totalMs,
			"max_ms":    item.maxMs,
			"tokens":    item.tokens,
		})
	}
	return out
}

func weightedNumber(left *float64, leftWeight float64, right *float64, rightWeight float64) any {
	return derefNumberOrNil(weightedNumberPtr(left, leftWeight, right, rightWeight))
}

func weightedNumberPtr(left *float64, leftWeight float64, right *float64, rightWeight float64) *float64 {
	if left == nil && right == nil {
		return nil
	}
	if left == nil {
		val := *right
		return &val
	}
	if right == nil {
		val := *left
		return &val
	}
	var val float64
	switch {
	case leftWeight <= 0 && rightWeight <= 0:
		val = (*left + *right) / 2
	case leftWeight <= 0:
		val = *right
	case rightWeight <= 0:
		val = *left
	default:
		val = (*left*leftWeight + *right*rightWeight) / (leftWeight + rightWeight)
	}
	return &val
}

func ratioOrNil(numerator, denominator float64) any {
	if denominator <= 0 {
		return nil
	}
	return numerator / denominator
}

func percentOrNil(numerator, denominator float64) any {
	if denominator <= 0 {
		return nil
	}
	return numerator * 100.0 / denominator
}

func derefNumberOrNil(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}
