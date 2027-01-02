package db

import (
	"context"
	"encoding/json"
	"math/big"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/yourbatis"
)

type SessionUsageTotals struct {
	ListCostCents             int64
	InputTokens               int64
	OutputTokens              int64
	CacheReadInputTokens      int64
	CacheCreationInputTokens  int64
	CacheWrite5mTokens        int64
	CacheWrite1hTokens        int64
	WebSearchRequests         int64
	ActiveSeconds             float64
	ListCostUSD               string
	ModelCostUSD              string
	ToolCostUSD               string
	ModelRequestMilliseconds  int64
	SessionActiveMilliseconds int64
	RuntimeCostUSD            string
}

type WebSearchDay struct {
	Day      string
	Name     string
	CNY      string
	Per      string
	Exchange string
	Searches int64
}

func (d *DB) SumSessionUsageTotals(ctx context.Context, workspaceUUID, sessionExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotalsWithSession(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, ""), true, nil)
}

func (d *DB) SumSessionCostTotals(ctx context.Context, workspaceUUID, sessionExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotalsWithSession(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, ""), false, nil)
}

func (d *DB) SumSessionThreadUsageTotals(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotalsWithSession(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, threadExternalID), false, nil)
}

func (d *DB) SyncSessionUsage(
	ctx context.Context,
	workspaceUUID string,
	sessionExternalID string,
	buildUsage func(SessionUsageTotals, json.RawMessage) json.RawMessage,
) (Session, SessionUsageTotals, json.RawMessage, bool, error) {
	var session Session
	var totals SessionUsageTotals
	var usage json.RawMessage
	var found bool
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		row, ok, err := sessionMapper.LockSessionForEvents(ctx, workspaceUUID, sessionExternalID)
		if err != nil || !ok {
			return err
		}
		found = true
		session = row.session()
		totals, err = sumUsageTotalsWithSession(ctx, executor, usageTotalsParams(workspaceUUID, sessionExternalID, ""), false, &session)
		if err != nil {
			return err
		}
		usage = buildUsage(totals, session.Budget)
		if _, err := sessionMapper.SetUsage(ctx, session.WorkspaceUUID, session.ExternalID, agentJSONArg(usage)); err != nil {
			return err
		}
		session.Usage = usage
		return nil
	})
	if err != nil || !found {
		return Session{}, SessionUsageTotals{}, nil, false, err
	}
	return session, totals, usage, true, nil
}

func (d *DB) CountWebSearches(ctx context.Context, query UsageQuery) ([]WebSearchDay, error) {
	if len(query.WorkspaceUUIDs) == 0 {
		return []WebSearchDay{}, nil
	}
	rows, err := NewSessionUsageMapper(d.mapperDB).CountWebSearches(ctx, query)
	if err != nil {
		return nil, err
	}
	counts := make([]WebSearchDay, len(rows))
	for i, row := range rows {
		counts[i] = WebSearchDay{Day: row.Day, Name: row.Name, CNY: row.CNY, Per: row.Per, Exchange: row.Exchange, Searches: row.Searches}
	}
	return counts, nil
}

func sumUsageTotalsWithSession(ctx context.Context, executor yourbatis.Executor, params sessionUsageTotalsParams, includeActiveSeconds bool, lockedSession *Session) (SessionUsageTotals, error) {
	mapper := NewSessionUsageMapper(executor)
	row, _, err := mapper.SumUsageTotals(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	var activeSeconds float64
	if includeActiveSeconds {
		activeSeconds, err = mapper.SumActiveSeconds(ctx, params)
		if err != nil {
			return SessionUsageTotals{}, err
		}
	}
	var prices []toolPriceCountRow
	if row.WebSearchRequests > 0 {
		prices, err = mapper.ListSessionToolPrices(ctx, params)
		if err != nil {
			return SessionUsageTotals{}, err
		}
	}
	var payloads []sessionModelPayloadRow
	var modelRequestMilliseconds int64
	if row.ModelRequestEndCount > 0 {
		payloads, err = mapper.ListSessionModelPayloads(ctx, params)
		if err != nil {
			return SessionUsageTotals{}, err
		}
		modelRequestMilliseconds, err = mapper.SumModelRequestMilliseconds(ctx, params)
		if err != nil {
			return SessionUsageTotals{}, err
		}
	}
	totals := SessionUsageTotals{
		ListCostCents:            row.ListCostCents,
		InputTokens:              row.InputTokens,
		OutputTokens:             row.OutputTokens,
		CacheReadInputTokens:     row.CacheReadInputTokens,
		CacheCreationInputTokens: row.CacheCreationInputTokens,
		CacheWrite5mTokens:       row.CacheWrite5mTokens,
		CacheWrite1hTokens:       row.CacheWrite1hTokens,
		WebSearchRequests:        row.WebSearchRequests,
		ActiveSeconds:            activeSeconds,
		ModelRequestMilliseconds: modelRequestMilliseconds,
	}
	model, tool := sessionUsageParts(payloads, prices)
	totals.ModelCostUSD = billing.FormatDollars(model)
	totals.ToolCostUSD = billing.FormatDollars(tool)
	dollars := new(big.Rat).Add(model, tool)
	if params.ThreadExternalID != "" {
		totals.ListCostUSD = billing.FormatDollars(dollars)
		return totals, nil
	}
	var rawUsage json.RawMessage
	if lockedSession != nil {
		rawUsage = lockedSession.Usage
	} else {
		session, found, err := NewSessionMapper(executor).FindByExternalIDWithoutActivity(ctx, params.WorkspaceUUID, params.SessionExternalID)
		if err != nil || !found {
			totals.ListCostUSD = billing.FormatDollars(dollars)
			return totals, err
		}
		rawUsage = session.session().Usage
	}
	totals.SessionActiveMilliseconds, totals.RuntimeCostUSD = usageDurations(rawUsage)
	if runtime, ok := new(big.Rat).SetString(totals.RuntimeCostUSD); ok && runtime.Sign() > 0 {
		dollars.Add(dollars, runtime)
	}
	totals.ListCostUSD = billing.FormatDollars(dollars)
	return totals, nil
}

func sessionUsageParts(payloads []sessionModelPayloadRow, prices []toolPriceCountRow) (*big.Rat, *big.Rat) {
	model := new(big.Rat)
	tool := new(big.Rat)
	for _, row := range payloads {
		model.Add(model, modelRequestDollars(row.Payload))
	}
	for _, row := range prices {
		tool.Add(tool, billing.ResolveSearchPrice(row.CNY, row.Per, row.Exchange).Dollars(row.Searches))
	}
	return model, tool
}

func usageListCostWithRuntime(ctx context.Context, executor yourbatis.Executor, workspaceUUID, sessionExternalID string, usage json.RawMessage) (json.RawMessage, error) {
	mapper := NewSessionUsageMapper(executor)
	params := usageTotalsParams(workspaceUUID, sessionExternalID, "")
	payloads, err := mapper.ListSessionModelPayloads(ctx, params)
	if err != nil {
		return nil, err
	}
	prices, err := mapper.ListSessionToolPrices(ctx, params)
	if err != nil {
		return nil, err
	}
	model, tool := sessionUsageParts(payloads, prices)
	dollars := new(big.Rat).Add(model, tool)
	_, runtime := usageDurations(usage)
	if amount, ok := new(big.Rat).SetString(runtime); ok && amount.Sign() > 0 {
		dollars.Add(dollars, amount)
	}
	return setUsageCosts(usage, billing.FormatDollars(dollars), billing.FormatDollars(model), billing.FormatDollars(tool))
}

func setUsageCosts(usage json.RawMessage, listCost, modelCost, toolCost string) (json.RawMessage, error) {
	payload := map[string]json.RawMessage{}
	if len(usage) > 0 {
		if err := json.Unmarshal(usage, &payload); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(map[string]string{"amount": listCost, "currency": "USD"})
	if err != nil {
		return nil, err
	}
	modelRaw, err := json.Marshal(modelCost)
	if err != nil {
		return nil, err
	}
	toolRaw, err := json.Marshal(toolCost)
	if err != nil {
		return nil, err
	}
	payload["list_cost"] = raw
	payload["model_cost_usd"] = modelRaw
	payload["tool_cost_usd"] = toolRaw
	return json.Marshal(payload)
}

func usageDurations(usage json.RawMessage) (int64, string) {
	if len(usage) == 0 {
		return 0, ""
	}
	var payload struct {
		SessionActiveMilliseconds int64  `json:"session_active_milliseconds"`
		RuntimeCostUSD            string `json:"runtime_cost_usd"`
	}
	if json.Unmarshal(usage, &payload) != nil {
		return 0, ""
	}
	return payload.SessionActiveMilliseconds, payload.RuntimeCostUSD
}

func (d *DB) CheckSessionBudget(ctx context.Context, session Session, limit int64) error {
	return checkSessionBudget(ctx, d.mapperDB, session, limit)
}

func checkSessionBudget(ctx context.Context, executor yourbatis.Executor, session Session, limit int64) error {
	if limit == 0 {
		return nil
	}
	totals, err := sumUsageTotalsWithSession(ctx, executor, usageTotalsParams(session.WorkspaceUUID, session.ExternalID, ""), true, nil)
	if err != nil {
		return err
	}
	if usageReachesBudget(totals, limit) {
		return ErrSessionBudgetNotRaised
	}
	return nil
}

func usageReachesBudget(totals SessionUsageTotals, limitCents int64) bool {
	if totals.ListCostUSD != "" {
		spent := new(big.Rat)
		if _, ok := spent.SetString(totals.ListCostUSD); !ok {
			return true
		}
		return spent.Cmp(new(big.Rat).SetFrac64(limitCents, 100)) >= 0
	}
	return limitCents <= billing.TotalListCostCents(totals.ListCostCents, totals.WebSearchRequests, totals.ActiveSeconds)
}
