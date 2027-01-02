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
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, "", sessionExternalID, ""), true)
}

func (d *DB) SumSessionCostTotals(ctx context.Context, workspaceUUID, sessionExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, "", sessionExternalID, ""), false)
}

func (d *DB) SumSessionThreadUsageTotals(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, "", sessionExternalID, threadExternalID), false)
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
	var sessionRow sessionRow
	var sessionFound bool
	if params.SessionUUID == "" {
		var err error
		sessionRow, sessionFound, err = NewSessionMapper(executor).FindByExternalIDWithoutActivity(ctx, params.WorkspaceUUID, params.SessionExternalID)
		if err != nil {
			return SessionUsageTotals{}, err
		}
		if sessionFound {
			params.SessionUUID = sessionRow.UUID
		}
	}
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
		if row.FallbackModelRequestCount > 0 {
			payloads, err = mapper.ListFallbackSessionModelPayloads(ctx, params)
			if err != nil {
				return SessionUsageTotals{}, err
			}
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
	model, tool := sessionUsageParts(row.ExactDecimalModelCostUSD, payloads, prices)
	totals.ModelCostUSD = billing.FormatDollars(model)
	totals.ToolCostUSD = billing.FormatDollars(tool)
	dollars := new(big.Rat).Add(model, tool)
	if params.ThreadExternalID != "" {
		totals.ListCostUSD = billing.FormatDollars(dollars)
		return totals, nil
	}
	if !sessionFound {
		sessionRow, sessionFound, err = NewSessionMapper(executor).FindByExternalIDWithoutActivity(ctx, params.WorkspaceUUID, params.SessionExternalID)
		if err != nil || !sessionFound {
			totals.ListCostUSD = billing.FormatDollars(dollars)
			return totals, err
		}
	}
	totals.SessionActiveMilliseconds, totals.RuntimeCostUSD = usageDurations(sessionRow.session().Usage)
	if runtime, ok := new(big.Rat).SetString(totals.RuntimeCostUSD); ok && runtime.Sign() > 0 {
		dollars.Add(dollars, runtime)
	}
	totals.ListCostUSD = billing.FormatDollars(dollars)
	return totals, nil
}

func sessionUsageParts(exactDecimalModelUSD string, payloads []sessionModelPayloadRow, prices []toolPriceCountRow) (*big.Rat, *big.Rat) {
	model := new(big.Rat)
	if exactDecimalModelUSD != "" {
		if amount, ok := new(big.Rat).SetString(exactDecimalModelUSD); ok && amount.Sign() > 0 {
			model.Add(model, amount)
		}
	}
	tool := new(big.Rat)
	for _, row := range payloads {
		model.Add(model, modelRequestDollars(row.Payload))
	}
	for _, row := range prices {
		tool.Add(tool, billing.ResolveSearchPrice(row.CNY, row.Per, row.Exchange).Dollars(row.Searches))
	}
	return model, tool
}

func usageListCostWithRuntime(ctx context.Context, executor yourbatis.Executor, workspaceUUID, sessionUUID, sessionExternalID string, usage json.RawMessage) (json.RawMessage, error) {
	mapper := NewSessionUsageMapper(executor)
	params := usageTotalsParams(workspaceUUID, sessionUUID, sessionExternalID, "")
	summary, _, err := mapper.SumSessionModelCostSummary(ctx, params)
	if err != nil {
		return nil, err
	}
	var payloads []sessionModelPayloadRow
	if summary.FallbackModelRequestCount > 0 {
		payloads, err = mapper.ListFallbackSessionModelPayloads(ctx, params)
		if err != nil {
			return nil, err
		}
	}
	var prices []toolPriceCountRow
	if summary.HasToolResult {
		prices, err = mapper.ListSessionToolPrices(ctx, params)
		if err != nil {
			return nil, err
		}
	}
	model, tool := sessionUsageParts(summary.ExactDecimalModelCostUSD, payloads, prices)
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
	totals, err := sumUsageTotals(ctx, executor, usageTotalsParams(session.WorkspaceUUID, session.UUID, session.ExternalID, ""), true)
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
