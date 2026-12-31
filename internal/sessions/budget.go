package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/common/jsonx"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
)

func (h *Handler) prepareCreateBudget(ctx context.Context, principal auth.Principal, snapshot, raw json.RawMessage) (json.RawMessage, error) {
	budget, _, err := ParseBudgetInput(raw)
	if err != nil {
		return nil, invalidRequest(err)
	}
	if budget == nil {
		return nil, nil
	}
	if err := h.codeSessions.Billing().ValidateSnapshot(ctx, principal.OrganizationUUID, principal.WorkspaceUUID, snapshot); err != nil {
		return nil, invalidRequest(err)
	}
	encoded, err := httpapi.MarshalRaw(budget)
	if err != nil {
		return nil, invalidRequest(err)
	}
	return encoded, nil
}

// settlementEventTypes are the only client events accepted once a session is
// at or over its budget: they settle work already in progress and never start
// a new model request.
var settlementEventTypes = map[string]bool{
	"user.tool_confirmation":  true,
	"user.tool_result":        true,
	"user.custom_tool_result": true,
	"user.interrupt":          true,
}

// ParseBudgetInput validates a raw budget object from a create/update request.
// A JSON null means "remove the budget"; an absent field is represented by an
// empty raw value.
func ParseBudgetInput(raw json.RawMessage) (*billing.Budget, bool, error) {
	if len(raw) == 0 {
		return nil, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if string(trimmed) == "null" {
		return nil, true, nil
	}
	budget, err := billing.ParseBudget(trimmed)
	if err != nil {
		return nil, false, err
	}
	return &budget, false, nil
}

// budgetGate rejects client events that would start new work on a paused
// session, listing the settlement events that remain accepted.
func budgetGate(eventType string) error {
	if settlementEventTypes[eventType] {
		return nil
	}
	return apperr.New(apperr.InvalidArgument,
		"session budget reached: only settlement events (user.tool_confirmation, user.tool_result, user.custom_tool_result, user.interrupt) are accepted",
		errors.New("session budget reached"),
	)
}

// sessionUsageJSON renders the contract-shaped usage object for a session or
// thread. budget is echoed verbatim (null when absent).
func costOrZero(amount string) string {
	if amount == "" {
		return "0.000000"
	}
	return amount
}

func sessionUsageJSON(totals db.SessionUsageTotals, budget json.RawMessage) json.RawMessage {
	amount := totals.ListCostUSD
	if amount == "" {
		amount = "0.000000"
	}
	payload := map[string]any{
		"input_tokens":            totals.InputTokens,
		"output_tokens":           totals.OutputTokens,
		"cache_read_input_tokens": totals.CacheReadInputTokens,
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": totals.CacheWrite5mTokens,
			"ephemeral_1h_input_tokens": totals.CacheWrite1hTokens,
		},
		"list_cost":                  map[string]string{"amount": amount, "currency": billing.CurrencyUSD},
		"model_cost_usd":             costOrZero(totals.ModelCostUSD),
		"tool_cost_usd":              costOrZero(totals.ToolCostUSD),
		"model_request_milliseconds": totals.ModelRequestMilliseconds,
		"server_tool_use": map[string]any{
			"web_search_requests": totals.WebSearchRequests,
			"web_fetch_requests":  0,
		},
	}
	if totals.SessionActiveMilliseconds > 0 {
		payload["session_active_milliseconds"] = totals.SessionActiveMilliseconds
	}
	if totals.RuntimeCostUSD != "" {
		payload["runtime_cost_usd"] = totals.RuntimeCostUSD
	}
	if len(budget) > 0 && string(budget) != "null" {
		payload["budget"] = json.RawMessage(budget)
	} else {
		payload["budget"] = nil
	}
	raw, err := httpapi.MarshalRaw(payload)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

// filterEventsAtBudgetCap enforces the settlement-only admission rule for a
// session paused at its budget. Non-settlement events are rejected with a 400
// listing the accepted settlement events; user.interrupt is accepted and
// ignored (dropped).
func filterEventsAtBudgetCap(inputs []json.RawMessage) ([]json.RawMessage, error) {
	filtered := make([]json.RawMessage, 0, len(inputs))
	for _, raw := range inputs {
		var probe map[string]any
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, invalidRequest(errors.New("event must be an object"))
		}
		eventType, _ := probe["type"].(string)
		if !settlementEventTypes[eventType] {
			return nil, budgetGate(eventType)
		}
		if eventType == "user.interrupt" {
			continue
		}
		filtered = append(filtered, raw)
	}
	return filtered, nil
}

// sessionBudgetAmount parses the stored budget, returning (0, false) when unset.
func sessionBudgetAmount(session db.Session) (int64, bool) {
	if len(session.Budget) == 0 {
		return 0, false
	}
	budget, err := billing.ParseBudget(session.Budget)
	if err != nil {
		return 0, false
	}
	return budget.MaxListCost.Amount, true
}

func sessionCostReached(totals db.SessionUsageTotals, budgetCents int64) bool {
	if totals.ListCostUSD == "" {
		return false
	}
	spent := new(big.Rat)
	if _, ok := spent.SetString(totals.ListCostUSD); !ok {
		return true
	}
	return spent.Cmp(new(big.Rat).SetFrac64(budgetCents, 100)) >= 0
}

type sessionBudgetStore interface {
	GetSessionCore(ctx context.Context, workspaceUUID, sessionID string) (db.Session, bool, error)
	SumSessionCostTotals(ctx context.Context, workspaceUUID, sessionID string) (db.SessionUsageTotals, error)
	SetSessionUsage(ctx context.Context, workspaceUUID, sessionID string, usage json.RawMessage) error
	AppendSessionBudgetReachedEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, transition db.SessionBudgetTransition) (db.SessionEventChanges, error)
}

type handlerBudgetStore struct {
	handler *Handler
}

func (s handlerBudgetStore) GetSessionCore(ctx context.Context, workspaceUUID, sessionID string) (db.Session, bool, error) {
	return s.handler.db.GetSessionCore(ctx, workspaceUUID, sessionID)
}

func (s handlerBudgetStore) SumSessionCostTotals(ctx context.Context, workspaceUUID, sessionID string) (db.SessionUsageTotals, error) {
	return s.handler.db.SumSessionCostTotals(ctx, workspaceUUID, sessionID)
}

func (s handlerBudgetStore) SetSessionUsage(ctx context.Context, workspaceUUID, sessionID string, usage json.RawMessage) error {
	return s.handler.db.SetSessionUsage(ctx, workspaceUUID, sessionID, usage)
}

func (s handlerBudgetStore) AppendSessionBudgetReachedEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, transition db.SessionBudgetTransition) (db.SessionEventChanges, error) {
	return s.handler.eventPayloads.AppendSessionBudgetReachedEvents(ctx, workspaceUUID, sessionID, events, transition)
}

func (h *Handler) budgetStoreOrDefault() sessionBudgetStore {
	if h.budgetStore != nil {
		return h.budgetStore
	}
	return handlerBudgetStore{handler: h}
}

func (h *Handler) enforceBudgetAfterEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent) error {
	if h == nil || len(events) == 0 {
		return nil
	}
	interesting := false
	for _, event := range events {
		if event.EventType == "span.model_request_end" || event.EventType == "agent.tool_result" || event.EventType == "session.status_idle" || event.EventType == "session.thread_status_idle" {
			interesting = true
			break
		}
	}
	if !interesting {
		return nil
	}
	store := h.budgetStoreOrDefault()
	session, found, err := store.GetSessionCore(ctx, workspaceUUID, sessionID)
	if err != nil || !found {
		return err
	}
	totals, err := store.SumSessionCostTotals(ctx, workspaceUUID, sessionID)
	if err != nil {
		return fmt.Errorf("sum session usage: %w", err)
	}
	usage := sessionUsageJSON(totals, session.Budget)
	if err := store.SetSessionUsage(ctx, session.WorkspaceUUID, session.ExternalID, usage); err != nil {
		return fmt.Errorf("set session usage: %w", err)
	}
	budgetAmount, budgeted := sessionBudgetAmount(session)
	if !budgeted || session.BudgetReachedAt != nil {
		return nil
	}
	if !sessionCostReached(totals, budgetAmount) {
		return nil
	}
	now := time.Now().UTC()
	usageAt := now
	idleAt := now.Add(time.Microsecond)
	usageEvent := h.sessionUsageEvent(session, usage, usageAt)
	idleEvent := h.budgetReachedIdleEvent(session, idleAt)
	created, err := store.AppendSessionBudgetReachedEvents(ctx, session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{usageEvent, idleEvent}, db.SessionBudgetTransition{Budget: session.Budget, ReachedAt: now})
	if err != nil {
		return fmt.Errorf("append budget reached events: %w", err)
	}
	h.codeSessions.PurgeWorkerEvents(ctx, created.RetiredCodeSessionIDs)
	h.publishSessionEvents(ctx, created.Events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, created.Events)
	return nil
}

// sessionUsageEvent builds the session.usage snapshot event.
func (h *Handler) sessionUsageEvent(session db.Session, usage json.RawMessage, now time.Time) db.SessionEvent {
	eventID, _ := ids.New("sevt_")
	payload, err := httpapi.MarshalRaw(map[string]any{
		"id":           eventID,
		"type":         "session.usage",
		"usage":        json.RawMessage(usage),
		"budget":       jsonx.Default(session.Budget, "null"),
		"created_at":   httpapi.FormatTime(now),
		"processed_at": now.Format(time.RFC3339),
	})
	if err != nil {
		payload = json.RawMessage(`{"type":"session.usage"}`)
	}
	return db.SessionEvent{
		UUID:              uuid.NewV4().String(),
		ExternalID:        eventID,
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "session.usage",
		Payload:           payload,
		ProcessedAt:       now,
		CreatedAt:         now,
	}
}

// budgetReachedIdleEvent builds the terminal session.status_idle event with
// stop_reason budget_reached.
func (h *Handler) budgetReachedIdleEvent(session db.Session, now time.Time) db.SessionEvent {
	eventID, _ := ids.New("sevt_")
	payload, err := httpapi.MarshalRaw(map[string]any{
		"id":           eventID,
		"type":         "session.status_idle",
		"stop_reason":  map[string]any{"type": "budget_reached"},
		"created_at":   httpapi.FormatTime(now),
		"processed_at": now.Format(time.RFC3339),
	})
	if err != nil {
		payload = json.RawMessage(`{"type":"session.status_idle"}`)
	}
	return db.SessionEvent{
		UUID:              uuid.NewV4().String(),
		ExternalID:        eventID,
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "session.status_idle",
		Payload:           payload,
		ProcessedAt:       now,
		CreatedAt:         now,
	}
}
