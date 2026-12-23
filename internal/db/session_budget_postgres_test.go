//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"
)

func TestSessionBudgetTransitionPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	sessionUUID := seedTranscriptArchiveSession(t, database, scope)
	sessionID := "ses_" + sessionUUID
	_, err := NewSessionThreadMapper(store.mapperDB).Insert(t.Context(), sessionThreadWriteParameters(SessionThread{
		UUID: uuid.NewV4().String(), ExternalID: "sthr_budget", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		AgentSnapshot: json.RawMessage(`{}`), Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
		Status: "running", CreatedAt: time.Now().UTC(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	event := func(id, kind, payload string, at time.Time) SessionEvent {
		return SessionEvent{UUID: uuid.NewV4().String(), ExternalID: id, OrganizationUUID: scope.OrganizationUUID,
			WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
			EventType: kind, Payload: json.RawMessage(payload), CreatedAt: at, ProcessedAt: at}
	}
	setBudget := func(budget json.RawMessage, limit int64, removedAt *time.Time) Session {
		t.Helper()
		current, found, err := store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
		if err != nil || !found {
			t.Fatalf("加载会话：%v", err)
		}
		current.Budget, current.BudgetReachedAt, current.BudgetRemovedAt = budget, nil, removedAt
		update := event("sevt_"+uuid.NewV4().String(), "session.updated", `{"type":"session.updated"}`, now)
		updated, _, err := store.UpdateSession(t.Context(), current, update, limit)
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	session := setBudget(json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"1","currency":"USD"}}`), 1, nil)
	usage := event("sevt_budget_usage", "session.usage", `{"type":"session.usage"}`, now)
	idle := event("sevt_budget_idle", "session.status_idle", `{"type":"session.status_idle","stop_reason":{"type":"budget_reached"}}`, now.Add(time.Microsecond))
	transition := SessionBudgetTransition{Budget: session.Budget, ReachedAt: now}
	previousStart := event("sevt_before_cap_start", "span.model_request_start", `{"model":"priced"}`, now)
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{previousStart}); err != nil {
		t.Fatal(err)
	}

	broken := idle
	broken.Payload = json.RawMessage(`{`)
	if _, err := store.AppendSessionBudgetReachedEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{usage, broken}, transition); err == nil {
		t.Fatal("非法事件没有导致事务失败")
	}
	session, _, err = store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || session.BudgetReachedAt != nil {
		t.Fatalf("触顶标记未回滚：%+v，%v", session.BudgetReachedAt, err)
	}
	if _, err := store.GetSessionEvent(t.Context(), scope.WorkspaceUUID, sessionID, usage.ExternalID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("用量事件未回滚：%v", err)
	}
	changes, err := store.AppendSessionBudgetReachedEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{usage, idle}, transition)
	if err != nil || len(changes.Events) < 2 {
		t.Fatalf("重试未成功：%+v，%v", changes, err)
	}
	session, _, err = store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || session.BudgetReachedAt == nil || session.Status != "idle" {
		t.Fatalf("触顶状态未保存：%+v，%v", session, err)
	}
	changes, err = store.AppendSessionBudgetReachedEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{usage, idle}, transition)
	if err != nil || len(changes.Events) != 0 {
		t.Fatalf("重复执行产生事件：%+v，%v", changes, err)
	}
	start := event("sevt_after_cap_start", "span.model_request_start", `{"model":"priced"}`, now)
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{start}); !errors.Is(err, ErrSessionBudgetReached) {
		t.Fatalf("预算触顶后新模型请求应返回预算错误：%v", err)
	}
	if replay, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{previousStart}); err != nil || len(replay.Events) != 0 {
		t.Fatalf("已持久化开始事件重投失败：%v", err)
	}
	lateEnd := event("sevt_late_end", "span.model_request_end", `{"model_usage":{"input_tokens":0,"output_tokens":0}}`, now)
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{lateEnd}); err != nil {
		t.Fatalf("已开始的请求不能结算：%v", err)
	}

	for _, late := range []SessionEvent{
		event("late_running", "session.status_running", `{"type":"session.status_running"}`, now),
		event("late_idle", "session.status_idle", `{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`, now),
		event("late_primary_running", "session.thread_status_running", `{"type":"session.thread_status_running"}`, now),
	} {
		changes, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{late})
		if err != nil || len(changes.Events) != 0 {
			t.Fatalf("迟到状态覆盖预算暂停: %s, %+v, %v", late.EventType, changes, err)
		}
	}

	setBudget(json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"100","currency":"USD"}}`), 100, nil)
	changes, err = store.AppendSessionBudgetReachedEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{usage, idle}, transition)
	if err != nil || len(changes.Events) != 0 {
		t.Fatalf("旧预算覆盖新预算：%+v，%v", changes, err)
	}
	session, _, err = store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || session.BudgetReachedAt != nil {
		t.Fatalf("新预算被旧触顶标记污染：%v", err)
	}
	primary, err := NewSessionThreadMapper(store.mapperDB).FindPrimary(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	message := event("sevt_resume_message", "user.message", `{"type":"user.message","content":"continue"}`, now)
	if err := rejectPausedSessionInput(t.Context(), store.mapperDB, session, primary.thread(), []SessionEvent{message}); err != nil {
		t.Fatalf("提高预算后消息仍被暂停：%v", err)
	}
	child := primary.thread()
	child.UUID, child.ExternalID = uuid.NewV4().String(), "sthr_child"
	child.ParentThreadUUID, child.ParentThreadExternalID = &primary.UUID, &primary.ExternalID
	if _, err := NewSessionThreadMapper(store.mapperDB).Insert(t.Context(), sessionThreadWriteParameters(child)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), "UPDATE code_sessions SET worker_status = 'running' WHERE uuid = $1", scope.CodeSessionUUID); err != nil {
		t.Fatal(err)
	}
	childRunning := event("sevt_child_running", "session.thread_status_running", `{}`, now)
	childRunning.StatusThreadID = child.ExternalID
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{childRunning, start}); err != nil {
		t.Fatal(err)
	}
	primary, err = NewSessionThreadMapper(store.mapperDB).FindPrimary(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || primary.Status != "running" {
		t.Fatalf("子线程先运行后，主线程恢复模型请求时状态应为 running，实际为 %q：%v", primary.Status, err)
	}
	childIdle := event("sevt_child_idle", "session.thread_status_idle", `{"stop_reason":{"type":"end_turn"}}`, now)
	childIdle.StatusThreadID = child.ExternalID
	if _, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{childIdle}); err != nil {
		t.Fatal(err)
	}
	session, _, err = store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || session.Status != "running" {
		t.Fatalf("子线程结束时，主线程仍在执行，会话状态为 %q：%v", session.Status, err)
	}
	finished := event("resumed_idle", "session.status_idle", `{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`, now)
	if changes, err := store.AppendSessionEventsIfAbsent(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{finished}); err != nil || len(changes.Events) == 0 {
		t.Fatalf("提高预算后无法正常结束: %+v, %v", changes, err)
	}
	setBudget(nil, 0, &now)
	if _, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{message}, nil); err != nil {
		t.Fatalf("移除预算后消息仍被暂停：%v", err)
	}

	metered := event("sevt_search_end", "span.model_request_end", `{"model_usage":{"server_tool_use":{"web_search_requests":3}},"billing":{"list_cost":"2","currency":"USD"}}`, now)
	search := event("sevt_web_search", "agent.tool_use", `{"name":"web_search"}`, now)
	failed := event("sevt_web_search_failed", "agent.tool_result", `{"tool_use_id":"sevt_web_search","is_error":true}`, now)
	successUse := event("sevt_web_search_ok", "agent.tool_use", `{"name":"web_search"}`, now)
	success := event("sevt_web_search_result", "agent.tool_result", `{"tool_use_id":"sevt_web_search_ok","is_error":false}`, now)
	if _, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{metered, search, failed, successUse, success}, nil); err != nil {
		t.Fatal(err)
	}
	totals, err := store.SumSessionUsageTotals(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || totals.WebSearchRequests != 1 || totals.ListCostCents != 2 {
		t.Fatalf("搜索计量聚合错误：%+v，%v", totals, err)
	}

	analytics, err := store.AggregateUsage(t.Context(), UsageQuery{OrganizationUUID: scope.OrganizationUUID, WorkspaceUUIDs: []string{scope.WorkspaceUUID}, SessionID: sessionID, Start: now.Add(-time.Hour), End: now.Add(time.Hour), AsOf: time.Now().Add(time.Hour), Timezone: "UTC"})
	if err != nil || len(analytics) != 1 || analytics[0].ModelCents != totals.ListCostCents || analytics[0].SearchRequests != 0 {
		t.Fatalf("分析与会话分项不一致：%+v %+v %v", analytics, totals, err)
	}
	if count, err := store.BackfillUsageRecords(t.Context(), 500); err != nil || count != 0 {
		t.Fatalf("已计量事件被重复回填：%d %v", count, err)
	}
}

func TestSessionUsageEventIncludesModelRequestMillisecondsPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	sessionUUID := seedTranscriptArchiveSession(t, database, scope)
	sessionID := "ses_" + sessionUUID
	now := time.Now().UTC().Truncate(time.Microsecond)
	insertedPrimary, err := NewSessionThreadMapper(store.mapperDB).Insert(t.Context(), sessionThreadWriteParameters(SessionThread{
		UUID: uuid.NewV4().String(), ExternalID: "sthr_ms_primary", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		AgentSnapshot: json.RawMessage(`{}`), Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
		Status: "idle", CreatedAt: now,
	}))
	if err != nil {
		t.Fatal(err)
	}
	primary := insertedPrimary.thread()
	event := func(id, kind, payload string, at time.Time) SessionEvent {
		return SessionEvent{
			UUID: uuid.NewV4().String(), ExternalID: id, OrganizationUUID: scope.OrganizationUUID,
			WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
			ThreadUUID: &primary.UUID, ThreadExternalID: &primary.ExternalID,
			EventType: kind, Payload: json.RawMessage(payload), CreatedAt: at, ProcessedAt: at,
		}
	}
	running := event("sevt_ms_running", "session.thread_status_running", `{"type":"session.thread_status_running"}`, now)
	start := event("sevt_ms_start", "span.model_request_start", `{"type":"span.model_request_start","model":"default/deepseek/deepseek-flash"}`, now)
	endAt := now.Add(1500 * time.Millisecond)
	end := event("sevt_ms_end", "span.model_request_end", `{"type":"span.model_request_end","model_request_start_id":"sevt_ms_start","model_usage":{"input_tokens":10,"output_tokens":5}}`, endAt)
	idle := event("sevt_ms_idle", "session.thread_status_idle", `{"type":"session.thread_status_idle","stop_reason":{"type":"end_turn"}}`, endAt.Add(time.Millisecond))
	if _, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{running, start}, nil); err != nil {
		t.Fatal(err)
	}
	res, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{end, idle}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var usagePayload struct {
		Usage struct {
			ModelRequestMilliseconds int64 `json:"model_request_milliseconds"`
		} `json:"usage"`
	}
	foundUsage := false
	for _, ev := range res.Events {
		if ev.EventType == "session.usage" {
			foundUsage = true
			if err := json.Unmarshal(ev.Payload, &usagePayload); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !foundUsage {
		t.Fatalf("missing session.usage in batch events: %+v", res.Events)
	}
	totals, err := store.SumSessionUsageTotals(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if usagePayload.Usage.ModelRequestMilliseconds != 1500 || totals.ModelRequestMilliseconds != 1500 {
		t.Fatalf("usage event ms=%d totals ms=%d, want 1500", usagePayload.Usage.ModelRequestMilliseconds, totals.ModelRequestMilliseconds)
	}
}

func TestCloudHarnessClosesOrphanedModelRequestStartPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	sessionUUID := seedTranscriptArchiveSession(t, database, scope)
	sessionID := "ses_" + sessionUUID
	if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET execution_runtime = 'cloud_harness' WHERE uuid = $1`, sessionUUID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	insertedPrimary, err := NewSessionThreadMapper(store.mapperDB).Insert(t.Context(), sessionThreadWriteParameters(SessionThread{
		UUID: uuid.NewV4().String(), ExternalID: "sthr_orphan_primary", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		AgentSnapshot: json.RawMessage(`{}`), Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
		Status: "idle", CreatedAt: now,
	}))
	if err != nil {
		t.Fatal(err)
	}
	primary := insertedPrimary.thread()
	event := func(id, kind, payload string, at time.Time) SessionEvent {
		return SessionEvent{
			UUID: uuid.NewV4().String(), ExternalID: id, OrganizationUUID: scope.OrganizationUUID,
			WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
			ThreadUUID: &primary.UUID, ThreadExternalID: &primary.ExternalID,
			EventType: kind, Payload: json.RawMessage(payload), CreatedAt: at, ProcessedAt: at,
		}
	}
	running := event("sevt_orphan_run", "session.thread_status_running", `{"type":"session.thread_status_running"}`, now)
	start1 := event("sevt_orphan_s1", "span.model_request_start", `{"type":"span.model_request_start","model":"default/deepseek/deepseek-flash"}`, now.Add(time.Millisecond))
	start2 := event("sevt_orphan_s2", "span.model_request_start", `{"type":"span.model_request_start","model":"default/deepseek/deepseek-flash"}`, now.Add(time.Second))
	end2 := event("sevt_orphan_s2_end", "span.model_request_end", `{"type":"span.model_request_end","model_request_start_id":"sevt_orphan_s2","model_usage":{"input_tokens":5,"output_tokens":2}}`, now.Add(2*time.Second))
	start3 := event("sevt_orphan_s3", "span.model_request_start", `{"type":"span.model_request_start","model":"default/deepseek/deepseek-flash"}`, now.Add(3*time.Second))

	if _, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{running, start1}, nil); err != nil {
		t.Fatal(err)
	}
	res2, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{start2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Events) != 2 || res2.Events[0].EventType != "span.model_request_end" || res2.Events[0].ExternalID != "sevt_orphan_s1_end" || res2.Events[1].ExternalID != "sevt_orphan_s2" {
		t.Fatalf("unexpected start2 batch: %+v", res2.Events)
	}
	res3, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{end2, start3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Events) != 2 || res3.Events[0].ExternalID != "sevt_orphan_s2_end" || res3.Events[1].ExternalID != "sevt_orphan_s3" {
		t.Fatalf("unexpected end2+start3 batch: %+v", res3.Events)
	}
	var records int64
	if err := database.QueryRowContext(t.Context(), `SELECT count(*) FROM usage_records WHERE session_uuid = $1 AND source = 'managed_agents'`, sessionUUID).Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 2 {
		t.Fatalf("usage_records=%d, want 2", records)
	}
}

func TestSyncSessionUsagePreservesClosedIntervalPostgres(t *testing.T) {
	store, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	sessionUUID := seedTranscriptArchiveSession(t, database, scope)
	sessionID := "ses_" + sessionUUID
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := NewSessionThreadMapper(store.mapperDB).Insert(t.Context(), sessionThreadWriteParameters(SessionThread{
		UUID: uuid.NewV4().String(), ExternalID: "sthr_sync_usage", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		AgentSnapshot: json.RawMessage(`{}`), Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
		Status: "running", CreatedAt: now,
	})); err != nil {
		t.Fatal(err)
	}
	budget := json.RawMessage(`{"type":"limit","max_list_cost":{"amount":"1","currency":"USD"}}`)
	current, found, err := store.GetSession(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil || !found {
		t.Fatalf("load session: found=%v err=%v", found, err)
	}
	current.Budget = budget
	updateEvent := SessionEvent{
		UUID: uuid.NewV4().String(), ExternalID: "sevt_sync_budget", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		EventType: "session.updated", Payload: json.RawMessage(`{"type":"session.updated"}`),
		CreatedAt: now, ProcessedAt: now,
	}
	session, _, err := store.UpdateSession(t.Context(), current, updateEvent, 1)
	if err != nil {
		t.Fatal(err)
	}
	runningEvent := SessionEvent{
		UUID: uuid.NewV4().String(), ExternalID: "sevt_sync_running", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		EventType: "session.status_running", Payload: json.RawMessage(`{"type":"session.status_running"}`),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.AppendSessionEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{runningEvent}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE sessions SET usage = jsonb_set(usage, '{runtime_cost_usd}', '"0.001234"', true) WHERE uuid = $1`, sessionUUID); err != nil {
		t.Fatal(err)
	}

	pauseAt := now.Add(5 * time.Second)
	usageEvent := SessionEvent{
		UUID: uuid.NewV4().String(), ExternalID: "sevt_sync_usage", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		EventType: "session.usage", Payload: json.RawMessage(`{"type":"session.usage"}`),
		CreatedAt: pauseAt, ProcessedAt: pauseAt,
	}
	idleEvent := SessionEvent{
		UUID: uuid.NewV4().String(), ExternalID: "sevt_sync_idle", OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID: scope.WorkspaceUUID, SessionUUID: sessionUUID, SessionExternalID: sessionID,
		EventType: "session.status_idle", Payload: json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"budget_reached"}}`),
		CreatedAt: pauseAt.Add(time.Microsecond), ProcessedAt: pauseAt.Add(time.Microsecond),
	}
	format := func(totals SessionUsageTotals, rawBudget json.RawMessage) json.RawMessage {
		payload := map[string]any{
			"input_tokens":   totals.InputTokens,
			"output_tokens":  totals.OutputTokens,
			"active_seconds": totals.ActiveSeconds,
		}
		if totals.SessionActiveMilliseconds > 0 {
			payload["session_active_milliseconds"] = totals.SessionActiveMilliseconds
		}
		if totals.RuntimeCostUSD != "" {
			payload["runtime_cost_usd"] = totals.RuntimeCostUSD
		}
		if len(rawBudget) > 0 && string(rawBudget) != "null" {
			payload["budget"] = json.RawMessage(rawBudget)
		} else {
			payload["budget"] = nil
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := store.AppendSessionBudgetReachedEvents(t.Context(), scope.WorkspaceUUID, sessionID, []SessionEvent{usageEvent, idleEvent}, SessionBudgetTransition{Budget: session.Budget, ReachedAt: pauseAt})
		errCh <- err
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, _, err := store.SyncSessionUsage(t.Context(), scope.WorkspaceUUID, sessionID, format)
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	_, syncedTotals, syncedUsage, found, err := store.SyncSessionUsage(t.Context(), scope.WorkspaceUUID, sessionID, format)
	if err != nil || !found {
		t.Fatalf("sync after pause: found=%v err=%v", found, err)
	}
	if syncedTotals.SessionActiveMilliseconds != 5000 || syncedTotals.RuntimeCostUSD != "0.001234" {
		t.Fatalf("synced totals lost closed interval: ms=%d runtime=%q", syncedTotals.SessionActiveMilliseconds, syncedTotals.RuntimeCostUSD)
	}
	totals, err := store.SumSessionUsageTotals(t.Context(), scope.WorkspaceUUID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if totals.SessionActiveMilliseconds != 5000 || totals.RuntimeCostUSD != "0.001234" {
		t.Fatalf("sum totals lost closed interval: ms=%d runtime=%q", totals.SessionActiveMilliseconds, totals.RuntimeCostUSD)
	}
	var stored struct {
		SessionActiveMilliseconds int64  `json:"session_active_milliseconds"`
		RuntimeCostUSD            string `json:"runtime_cost_usd"`
	}
	if err := json.Unmarshal(syncedUsage, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.SessionActiveMilliseconds != 5000 || stored.RuntimeCostUSD != "0.001234" {
		t.Fatalf("stored usage lost closed interval: %s", string(syncedUsage))
	}
}
