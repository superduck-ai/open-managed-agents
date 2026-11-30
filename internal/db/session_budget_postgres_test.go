//go:build integration

package db

import (
	"encoding/json"
	"errors"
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
