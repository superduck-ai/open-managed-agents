package sessioncontract

import (
	"encoding/json"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
)

type SessionUsageSnapshot struct {
	InputTokens               int64
	OutputTokens              int64
	CacheReadInputTokens      int64
	CacheWrite5mTokens        int64
	CacheWrite1hTokens        int64
	ListCostUSD               string
	ModelCostUSD              string
	ToolCostUSD               string
	ModelRequestMilliseconds  int64
	ActiveSeconds             float64
	WebSearchRequests         int64
	SessionActiveMilliseconds int64
	RuntimeCostUSD            string
	Budget                    json.RawMessage
}

func RenderSessionUsageJSON(snapshot SessionUsageSnapshot) json.RawMessage {
	return renderSessionUsageJSON(snapshot, true)
}

func RenderPersistedSessionUsageJSON(snapshot SessionUsageSnapshot) json.RawMessage {
	return renderSessionUsageJSON(snapshot, false)
}

func RenderSessionUsageFromRawJSON(raw json.RawMessage, activeSeconds float64, budget json.RawMessage) json.RawMessage {
	var parsed struct {
		InputTokens          int64 `json:"input_tokens"`
		OutputTokens         int64 `json:"output_tokens"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
		CacheCreation        struct {
			Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
			Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
		ListCost *struct {
			Amount   json.RawMessage `json:"amount"`
			Currency string          `json:"currency"`
		} `json:"list_cost"`
		ModelCostUSD              string `json:"model_cost_usd"`
		ToolCostUSD               string `json:"tool_cost_usd"`
		ModelRequestMilliseconds  int64  `json:"model_request_milliseconds"`
		SessionActiveMilliseconds int64  `json:"session_active_milliseconds"`
		RuntimeCostUSD            string `json:"runtime_cost_usd"`
		ServerToolUse             struct {
			WebSearchRequests int64 `json:"web_search_requests"`
		} `json:"server_tool_use"`
		Budget json.RawMessage `json:"budget"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	resolvedBudget := budget
	if len(resolvedBudget) == 0 || string(resolvedBudget) == "null" {
		resolvedBudget = parsed.Budget
	}
	snapshot := SessionUsageSnapshot{
		InputTokens:               parsed.InputTokens,
		OutputTokens:              parsed.OutputTokens,
		CacheReadInputTokens:      parsed.CacheReadInputTokens,
		CacheWrite5mTokens:        parsed.CacheCreation.Ephemeral5mInputTokens,
		CacheWrite1hTokens:        parsed.CacheCreation.Ephemeral1hInputTokens,
		ModelCostUSD:              parsed.ModelCostUSD,
		ToolCostUSD:               parsed.ToolCostUSD,
		ModelRequestMilliseconds:  parsed.ModelRequestMilliseconds,
		ActiveSeconds:             activeSeconds,
		WebSearchRequests:         parsed.ServerToolUse.WebSearchRequests,
		SessionActiveMilliseconds: parsed.SessionActiveMilliseconds,
		RuntimeCostUSD:            parsed.RuntimeCostUSD,
		Budget:                    resolvedBudget,
	}
	out := renderSessionUsageMap(snapshot, true)
	if parsed.ListCost != nil {
		out["list_cost"] = map[string]any{
			"amount":   parsed.ListCost.Amount,
			"currency": parsed.ListCost.Currency,
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func renderSessionUsageJSON(snapshot SessionUsageSnapshot, includeActiveSeconds bool) json.RawMessage {
	encoded, err := json.Marshal(renderSessionUsageMap(snapshot, includeActiveSeconds))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func renderSessionUsageMap(snapshot SessionUsageSnapshot, includeActiveSeconds bool) map[string]any {
	payload := map[string]any{
		"input_tokens":            snapshot.InputTokens,
		"output_tokens":           snapshot.OutputTokens,
		"cache_read_input_tokens": snapshot.CacheReadInputTokens,
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": snapshot.CacheWrite5mTokens,
			"ephemeral_1h_input_tokens": snapshot.CacheWrite1hTokens,
		},
		"list_cost":                  billing.CostAmount{Amount: billing.RoundDollarsToCents(snapshot.ListCostUSD), Currency: billing.CurrencyUSD},
		"model_cost_usd":             costOrZero(snapshot.ModelCostUSD),
		"tool_cost_usd":              costOrZero(snapshot.ToolCostUSD),
		"model_request_milliseconds": snapshot.ModelRequestMilliseconds,
		"server_tool_use": map[string]any{
			"web_search_requests": snapshot.WebSearchRequests,
			"web_fetch_requests":  0,
		},
	}
	if includeActiveSeconds {
		payload["active_seconds"] = snapshot.ActiveSeconds
	}
	if snapshot.SessionActiveMilliseconds > 0 {
		payload["session_active_milliseconds"] = snapshot.SessionActiveMilliseconds
	}
	if snapshot.RuntimeCostUSD != "" {
		payload["runtime_cost_usd"] = snapshot.RuntimeCostUSD
	}
	if len(snapshot.Budget) > 0 && string(snapshot.Budget) != "null" {
		payload["budget"] = json.RawMessage(snapshot.Budget)
	} else {
		payload["budget"] = nil
	}
	return payload
}

func costOrZero(amount string) string {
	if amount == "" {
		return "0.000000"
	}
	return amount
}
