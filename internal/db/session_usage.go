package db

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/yourbatis"
)

type SessionUsageTotals struct {
	ListCostMicroCents        int64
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
	params := usageTotalsParams(workspaceUUID, sessionExternalID, "")
	row, found, err := NewSessionUsageMapper(d.mapperDB).ReadRollup(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	if found {
		return row.totals()
	}
	var totals SessionUsageTotals
	err = d.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		session, err := lockSessionForEvents(ctx, NewSessionMapper(tx), workspaceUUID, sessionExternalID)
		if errors.Is(err, ErrNotFound) {
			totals, err = sumUsageTotals(ctx, tx, params)
			return err
		}
		if err != nil {
			return err
		}
		totals, err = refreshSessionUsage(ctx, tx, params, session)
		return err
	})
	return totals, err
}

func (d *DB) SyncSessionUsage(ctx context.Context, workspaceUUID, sessionExternalID string, format func(SessionUsageTotals, json.RawMessage) json.RawMessage) (Session, SessionUsageTotals, json.RawMessage, bool, error) {
	var session Session
	var totals SessionUsageTotals
	var usage json.RawMessage
	var found bool
	err := d.mapperDB.Transaction(ctx, func(tx yourbatis.Executor) error {
		locked, err := lockSessionForEvents(ctx, NewSessionMapper(tx), workspaceUUID, sessionExternalID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		totals, usage, err = syncSessionUsageTx(ctx, tx, &locked, format)
		if err != nil {
			return err
		}
		session = locked
		return nil
	})
	return session, totals, usage, found, err
}

func syncSessionUsageTx(ctx context.Context, tx yourbatis.Executor, locked *Session, format func(SessionUsageTotals, json.RawMessage) json.RawMessage) (SessionUsageTotals, json.RawMessage, error) {
	totals, err := refreshSessionUsage(ctx, tx, usageTotalsParams(locked.WorkspaceUUID, locked.ExternalID, ""), *locked)
	if err != nil {
		return SessionUsageTotals{}, nil, err
	}
	usage := format(totals, locked.Budget)
	persisted := stripDerivedUsageFields(usage)
	if _, err = NewSessionMapper(tx).SetUsage(ctx, locked.WorkspaceUUID, locked.ExternalID, agentJSONArg(persisted)); err != nil {
		return SessionUsageTotals{}, nil, err
	}
	locked.Usage = usage
	return totals, usage, nil
}

func refreshSessionUsage(ctx context.Context, tx yourbatis.Executor, params sessionUsageTotalsParams, session Session) (SessionUsageTotals, error) {
	m := NewSessionUsageMapper(tx)
	cached, found, err := m.ReadRollup(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	if found {
		if totals, parseErr := cached.totals(); parseErr == nil {
			return totals, nil
		}
	}
	model, tool, err := lockedSessionCosts(ctx, tx, session)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	if found {
		cached, found, err = m.ReadRollup(ctx, params)
		if err != nil {
			return SessionUsageTotals{}, err
		}
		if found {
			return cached.totals()
		}
	}
	row, _, err := m.SumUsageTotals(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	ms, err := m.SumModelRequestMilliseconds(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	if err = m.SaveRollup(ctx, session.WorkspaceUUID, session.UUID, row, ms); err != nil {
		return SessionUsageTotals{}, err
	}
	seconds, err := m.SumActiveSeconds(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	return usageTotals(row, seconds, ms, model, tool, session.Usage), nil
}

func (r sessionUsageRollupRow) totals() (SessionUsageTotals, error) {
	model, ok := new(big.Rat).SetString(r.Model)
	tool, tok := new(big.Rat).SetString(r.Tool)
	delta, dok := new(big.Rat).SetString(r.Delta)
	if !ok || !tok || !dok {
		return SessionUsageTotals{}, errors.New("invalid session cost rollup")
	}
	row := sessionUsageTotalsRow{
		ListCostMicroCents:       r.ListCostMicroCents,
		InputTokens:              r.InputTokens,
		OutputTokens:             r.OutputTokens,
		CacheReadInputTokens:     r.CacheReadInputTokens,
		CacheCreationInputTokens: r.CacheCreationInputTokens,
		CacheWrite5mTokens:       r.CacheWrite5mTokens,
		CacheWrite1hTokens:       r.CacheWrite1hTokens,
		WebSearchRequests:        r.WebSearchRequests,
	}
	return usageTotals(row, r.ActiveSeconds, r.Milliseconds, model.Add(model, delta), tool, r.Usage), nil
}

func (d *DB) SumSessionThreadUsageTotals(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (SessionUsageTotals, error) {
	return sumUsageTotals(ctx, d.mapperDB, usageTotalsParams(workspaceUUID, sessionExternalID, threadExternalID))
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

func sumUsageTotals(ctx context.Context, executor yourbatis.Executor, params sessionUsageTotalsParams) (SessionUsageTotals, error) {
	mapper := NewSessionUsageMapper(executor)
	row, _, err := mapper.SumUsageTotals(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	activeSeconds, err := mapper.SumActiveSeconds(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	prices, err := mapper.ListSessionToolPrices(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	payloads, err := mapper.ListSessionModelPayloads(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	modelRequestMilliseconds, err := mapper.SumModelRequestMilliseconds(ctx, params)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	model, tool := sessionUsageParts(payloads, prices)
	var usage json.RawMessage
	if params.ThreadExternalID == "" {
		session, found, err := NewSessionMapper(executor).FindByExternalID(ctx, params.WorkspaceUUID, params.SessionExternalID)
		if err != nil {
			return SessionUsageTotals{}, err
		}
		if found {
			usage = session.session().Usage
		}
	}
	return usageTotals(row, activeSeconds, modelRequestMilliseconds, model, tool, usage), nil
}

func usageTotals(row sessionUsageTotalsRow, activeSeconds float64, modelRequestMilliseconds int64, model, tool *big.Rat, usage json.RawMessage) SessionUsageTotals {
	totals := SessionUsageTotals{
		ListCostCents:            billing.RoundMicroCentsToCents(row.ListCostMicroCents),
		ListCostMicroCents:       row.ListCostMicroCents,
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
	totals.ModelCostUSD = billing.FormatDollars(model)
	totals.ToolCostUSD = billing.FormatDollars(tool)
	dollars := new(big.Rat).Add(model, tool)
	if usage != nil {
		totals.SessionActiveMilliseconds, totals.RuntimeCostUSD = usageDurations(usage)
	}
	if runtime, ok := new(big.Rat).SetString(totals.RuntimeCostUSD); ok && runtime.Sign() > 0 {
		dollars.Add(dollars, runtime)
	}
	totals.ListCostUSD = billing.FormatDollars(dollars)
	return totals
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

func settlementCosts(rows []settlementCostRow) (*big.Rat, *big.Rat, int64, int64) {
	var payloads []sessionModelPayloadRow
	var prices []toolPriceCountRow
	var searches, ms int64
	for _, row := range rows {
		if row.Payload != nil {
			payloads = append(payloads, sessionModelPayloadRow{Payload: row.Payload})
		}
		if row.Searches > 0 {
			prices = append(prices, toolPriceCountRow{CNY: row.CNY, Per: row.Per, Exchange: row.Exchange, Searches: row.Searches})
			searches += row.Searches
		}
		ms += row.Milliseconds
	}
	model, tool := sessionUsageParts(payloads, prices)
	return model, tool, searches, ms
}

func usageListCostWithRuntime(ctx context.Context, executor yourbatis.Executor, session Session) (json.RawMessage, error) {
	costs, err := NewHarnessLLMMapper(executor).LockCosts(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return nil, err
	}
	mapper := NewSessionUsageMapper(executor)
	params := usageTotalsParams(session.WorkspaceUUID, session.ExternalID, "")
	var ms int64
	var model, tool *big.Rat
	if costs.Model == "" && costs.Tool == "" {
		rows, err := mapper.ListSettlementCosts(ctx, params)
		if err != nil {
			return nil, err
		}
		var searches int64
		model, tool, searches, ms = settlementCosts(rows)
		if err := NewHarnessLLMMapper(executor).SaveCosts(ctx, session.WorkspaceUUID, session.UUID, model.RatString(), tool.RatString(), searches); err != nil {
			return nil, err
		}
	} else {
		model, tool, err = costs.resolveCosts(ctx, executor, session)
		if err != nil {
			return nil, err
		}
		ms, err = mapper.SumModelRequestMilliseconds(ctx, params)
		if err != nil {
			return nil, err
		}
	}
	totals := sessionCostTotals(session, model, tool)
	return setUsageCosts(session.Usage, totals.ListCostUSD, totals.ModelCostUSD, totals.ToolCostUSD, ms, session.Budget)
}

func sessionCostsTx(ctx context.Context, executor yourbatis.Executor, session Session) (SessionUsageTotals, error) {
	model, tool, err := lockedSessionCosts(ctx, executor, session)
	if err != nil {
		return SessionUsageTotals{}, err
	}
	return sessionCostTotals(session, model, tool), nil
}

func sessionCostTotals(session Session, model, tool *big.Rat) SessionUsageTotals {
	dollars := new(big.Rat).Add(model, tool)
	_, runtime := usageDurations(session.Usage)
	if amount, ok := new(big.Rat).SetString(runtime); ok && amount.Sign() > 0 {
		dollars.Add(dollars, amount)
	}
	return SessionUsageTotals{ListCostUSD: billing.FormatDollars(dollars), ModelCostUSD: billing.FormatDollars(model), ToolCostUSD: billing.FormatDollars(tool)}
}

func setUsageCosts(usage json.RawMessage, listCost, modelCost, toolCost string, modelRequestMilliseconds int64, budget json.RawMessage) (json.RawMessage, error) {
	payload := map[string]json.RawMessage{}
	if len(usage) > 0 {
		if err := json.Unmarshal(usage, &payload); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(billing.CostAmount{Amount: billing.RoundDollarsToCents(listCost), Currency: billing.CurrencyUSD})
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
	msRaw, err := json.Marshal(modelRequestMilliseconds)
	if err != nil {
		return nil, err
	}
	delete(payload, "active_seconds")
	payload["list_cost"] = raw
	payload["model_cost_usd"] = modelRaw
	payload["tool_cost_usd"] = toolRaw
	payload["model_request_milliseconds"] = msRaw
	if len(budget) > 0 && string(budget) != "null" {
		payload["budget"] = budget
	} else {
		payload["budget"] = json.RawMessage("null")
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

func (p costRollupRow) fitsBudget(ctx context.Context, tx yourbatis.Executor, s Session) (bool, error) {
	budget, err := billing.ParseBudget(s.Budget)
	if err != nil {
		return false, err
	}
	model, tool, err := p.resolveCosts(ctx, tx, s)
	if err != nil {
		return false, err
	}
	spent, ok := new(big.Rat).SetString(sessionCostTotals(s, model, tool).ListCostUSD)
	if !ok {
		return false, ErrInvalidState
	}
	pending, ok := new(big.Rat).SetString(p.Amount)
	if !ok || pending.Sign() < 0 {
		return false, ErrInvalidState
	}
	return spent.Add(spent, pending).Cmp(new(big.Rat).SetFrac64(budget.MaxListCost.Amount, 100)) < 0, nil
}

func checkHarnessModelBudget(ctx context.Context, executor yourbatis.Executor, session Session) error {
	if session.BudgetReachedAt != nil {
		return ErrSessionBudgetReached
	}
	if len(session.Budget) == 0 {
		return nil
	}
	budget, err := billing.ParseBudget(session.Budget)
	if err != nil {
		return err
	}
	totals, err := sessionCostsTx(ctx, executor, session)
	if err != nil {
		return err
	}
	if usageReachesBudget(totals, budget.MaxListCost.Amount) {
		return ErrSessionBudgetReached
	}
	return nil
}

func (d *DB) CheckSessionBudget(ctx context.Context, session Session, limit int64) error {
	return checkSessionBudget(ctx, d.mapperDB, session, limit)
}

func checkSessionBudget(ctx context.Context, executor yourbatis.Executor, session Session, limit int64) error {
	if limit == 0 {
		return nil
	}
	totals, err := sumUsageTotals(ctx, executor, usageTotalsParams(session.WorkspaceUUID, session.ExternalID, ""))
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
