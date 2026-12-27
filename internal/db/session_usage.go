package db

import (
	"context"
	"encoding/json"
	"math/big"
	"strconv"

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
	UnpricedModelRequests     int64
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
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, ""), true)
}

func (d *DB) SumSessionCostTotals(ctx context.Context, workspaceUUID, sessionExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, ""), false)
}

func (d *DB) SumSessionThreadUsageTotals(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, threadExternalID), false)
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

func sumUsageTotals(ctx context.Context, executor yourbatis.Executor, params sessionUsageTotalsParams, includeActiveSeconds bool) (SessionUsageTotals, error) {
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
	model, tool, unpriced := sessionUsageParts(payloads, prices)
	totals.UnpricedModelRequests = unpriced
	totals.ModelCostUSD = billing.FormatDollars(model)
	totals.ToolCostUSD = billing.FormatDollars(tool)
	dollars := new(big.Rat).Add(model, tool)
	if params.ThreadExternalID != "" {
		totals.ListCostUSD = billing.FormatDollars(dollars)
		return totals, nil
	}
	session, found, err := NewSessionMapper(executor).FindByExternalIDWithoutActivity(ctx, params.WorkspaceUUID, params.SessionExternalID)
	if err != nil || !found {
		totals.ListCostUSD = billing.FormatDollars(dollars)
		return totals, err
	}
	totals.SessionActiveMilliseconds, totals.RuntimeCostUSD = usageDurations(session.session().Usage)
	if runtime, ok := new(big.Rat).SetString(totals.RuntimeCostUSD); ok && runtime.Sign() > 0 {
		dollars.Add(dollars, runtime)
	}
	totals.ListCostUSD = billing.FormatDollars(dollars)
	return totals, nil
}

func sessionUsageParts(payloads []sessionModelPayloadRow, prices []toolPriceCountRow) (*big.Rat, *big.Rat, int64) {
	model := new(big.Rat)
	tool := new(big.Rat)
	var unpriced int64
	for _, row := range payloads {
		dollars, priced := modelRequestDollars(row.Payload)
		model.Add(model, dollars)
		if !priced {
			unpriced++
		}
	}
	for _, row := range prices {
		tool.Add(tool, billing.ResolveSearchPrice(row.CNY, row.Per, row.Exchange).Dollars(row.Searches))
	}
	return model, tool, unpriced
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
	model, tool, unpriced := sessionUsageParts(payloads, prices)
	dollars := new(big.Rat).Add(model, tool)
	_, runtime := usageDurations(usage)
	if amount, ok := new(big.Rat).SetString(runtime); ok && amount.Sign() > 0 {
		dollars.Add(dollars, amount)
	}
	return setUsageCosts(usage, usageCosts{
		listCost:              billing.FormatDollars(dollars),
		modelCost:             billing.FormatDollars(model),
		toolCost:              billing.FormatDollars(tool),
		unpricedModelRequests: unpriced,
	})
}

type usageCosts struct {
	listCost              string
	modelCost             string
	toolCost              string
	unpricedModelRequests int64
}

func setUsageCosts(usage json.RawMessage, costs usageCosts) (json.RawMessage, error) {
	payload := map[string]json.RawMessage{}
	if len(usage) > 0 {
		if err := json.Unmarshal(usage, &payload); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(map[string]string{"amount": costs.listCost, "currency": "USD"})
	if err != nil {
		return nil, err
	}
	modelRaw, err := json.Marshal(costs.modelCost)
	if err != nil {
		return nil, err
	}
	toolRaw, err := json.Marshal(costs.toolCost)
	if err != nil {
		return nil, err
	}
	payload["list_cost"] = raw
	payload["model_cost_usd"] = modelRaw
	payload["tool_cost_usd"] = toolRaw
	delete(payload, "unpriced_model_requests")
	if costs.unpricedModelRequests > 0 {
		payload["unpriced_model_requests"] = json.RawMessage(strconv.FormatInt(costs.unpricedModelRequests, 10))
	}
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
	totals, err := sumUsageTotals(ctx, executor, usageTotalsParams(session.WorkspaceUUID, session.ExternalID, ""), true)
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
