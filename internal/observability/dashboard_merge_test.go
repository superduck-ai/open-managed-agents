package observability

import "testing"

func TestMergeDashboardQueryRowsPassthroughSingleRuntime(t *testing.T) {
	exactSpan := []Row{{
		"interactions":          float64(10),
		"interactions_previous": float64(5),
		"duration_p50":          float64(321),
		"duration_p50_previous": float64(210),
		"duration_p95":          float64(987),
	}}
	emptyLog := []Row{{
		"interactions":          float64(0),
		"interactions_previous": float64(0),
		"duration_p50":          nil,
		"duration_p50_previous": nil,
		"duration_p95":          nil,
	}}
	got := mergeDashboardQueryRows("turns_summary", 1, emptyLog, exactSpan)
	if len(got) != 1 || numberOr(got[0]["duration_p95"]) != 987 {
		t.Fatalf("expected exact span passthrough, got %+v", got)
	}

	emptyPercentiles := []Row{{"p50": nil, "p90": nil, "p95": nil}}
	exactPercentiles := []Row{{"p50": float64(4), "p90": float64(8), "p95": float64(12)}}
	got = mergeDashboardQueryRows("turns_per_session", 1, exactPercentiles, emptyPercentiles)
	if len(got) != 1 || numberOr(got[0]["p95"]) != 12 {
		t.Fatalf("expected exact percentile passthrough, got %+v", got)
	}
}

func TestMergeDashboardQueryRowsCombinesBothStreams(t *testing.T) {
	toolsMerged := mergeDashboardQueryRows("tools_summary", 1,
		[]Row{{"calls": float64(10), "errors": float64(1), "total_ms": float64(100), "duration_p95": float64(20), "calls_previous": float64(0), "errors_previous": float64(0), "total_ms_previous": float64(0)}},
		[]Row{{"calls": float64(10), "errors": float64(3), "total_ms": float64(300), "duration_p95": float64(40), "calls_previous": float64(0), "errors_previous": float64(0), "total_ms_previous": float64(0)}},
	)
	if numberOr(toolsMerged[0]["calls"]) != 20 || numberOr(toolsMerged[0]["errors"]) != 4 || numberOr(toolsMerged[0]["error_rate"]) != 20 || numberOr(toolsMerged[0]["duration_avg"]) != 20 || numberOr(toolsMerged[0]["duration_p95"]) != 30 {
		t.Fatalf("unexpected tools merge: %+v", toolsMerged)
	}

	trendMerged := mergeDashboardQueryRows("token_trend", 100,
		[]Row{{"bucket_start": float64(1000), "series": "input", "value": float64(50)}},
		[]Row{{"bucket_start": float64(1000), "series": "input", "value": float64(75)}},
	)
	if len(trendMerged) != 1 || numberOr(trendMerged[0]["value"]) != 125 {
		t.Fatalf("unexpected token_trend merge: %+v", trendMerged)
	}

	latencyMerged := mergeDashboardQueryRows("model_latency_trend", 100,
		[]Row{{"bucket_start": float64(1000), "series": "p50", "value": float64(100)}},
		[]Row{{"bucket_start": float64(1000), "series": "p50", "value": float64(200)}},
	)
	if len(latencyMerged) != 1 || numberOr(latencyMerged[0]["value"]) != 150 {
		t.Fatalf("unexpected latency trend merge: %+v", latencyMerged)
	}

	optionsMerged := mergeDashboardQueryRows("model_names", 10,
		[]Row{{"name": "claude"}, {"name": "deepseek"}},
		[]Row{{"name": "deepseek"}, {"name": "gpt-5"}},
	)
	if len(optionsMerged) != 3 || text(optionsMerged[0]["name"]) != "claude" || text(optionsMerged[2]["name"]) != "gpt-5" {
		t.Fatalf("unexpected options merge: %+v", optionsMerged)
	}

	toolTable := mergeDashboardQueryRows("tool_table", 20,
		[]Row{{"tool": "bash", "server": "", "calls": float64(2), "errors": float64(0), "max_ms": float64(30), "total_ms": float64(40), "p95_ms": float64(30)}},
		[]Row{{"tool": "bash", "server": "", "calls": float64(2), "errors": float64(2), "max_ms": float64(50), "total_ms": float64(60), "p95_ms": float64(50)}},
	)
	if len(toolTable) != 1 || numberOr(toolTable[0]["calls"]) != 4 || numberOr(toolTable[0]["error_rate"]) != 50 || numberOr(toolTable[0]["avg_ms"]) != 25 || numberOr(toolTable[0]["share"]) != 100 {
		t.Fatalf("unexpected tool_table merge: %+v", toolTable)
	}
}
