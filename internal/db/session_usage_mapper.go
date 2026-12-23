package db

import (
	"context"
)

//go:generate go tool sqlmapgen -dir $PWD -mapper SessionUsageMapper -sql ./session_usage_mapper.xml -out ./session_usage_mapper.sqlmap.gen.go -dialect postgres

type sessionUsageTotalsRow struct {
	ListCostMicroCents       int64 `db:"list_cost_micro_cents"`
	InputTokens              int64 `db:"input_tokens"`
	OutputTokens             int64 `db:"output_tokens"`
	CacheReadInputTokens     int64 `db:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `db:"cache_creation_input_tokens"`
	CacheWrite5mTokens       int64 `db:"cache_write_5m_tokens"`
	CacheWrite1hTokens       int64 `db:"cache_write_1h_tokens"`
	WebSearchRequests        int64 `db:"web_search_requests"`
}

type sessionUsageRollupRow struct {
	ListCostMicroCents       int64   `db:"list_cost_micro_cents"`
	InputTokens              int64   `db:"input_tokens"`
	OutputTokens             int64   `db:"output_tokens"`
	CacheReadInputTokens     int64   `db:"cache_read_input_tokens"`
	CacheCreationInputTokens int64   `db:"cache_creation_input_tokens"`
	CacheWrite5mTokens       int64   `db:"cache_write_5m_tokens"`
	CacheWrite1hTokens       int64   `db:"cache_write_1h_tokens"`
	WebSearchRequests        int64   `db:"web_search_requests"`
	Model                    string  `db:"model_base"`
	Delta                    string  `db:"model_delta"`
	Tool                     string  `db:"tool_base"`
	Milliseconds             int64   `db:"model_request_ms"`
	ActiveSeconds            float64 `db:"active_seconds"`
	Usage                    []byte  `db:"usage"`
}

type webSearchDayRow struct {
	Day      string `db:"day"`
	Name     string `db:"name"`
	CNY      string `db:"cny"`
	Per      string `db:"per"`
	Exchange string `db:"exchange"`
	Searches int64  `db:"searches"`
}

type toolPriceCountRow struct {
	CNY      string `db:"cny"`
	Per      string `db:"per"`
	Exchange string `db:"exchange"`
	Searches int64  `db:"searches"`
}

type settlementCostRow struct {
	Payload      []byte `db:"payload"`
	CNY          string `db:"cny"`
	Per          string `db:"per"`
	Exchange     string `db:"exchange"`
	Searches     int64  `db:"searches"`
	Milliseconds int64  `db:"milliseconds"`
}

type sessionModelPayloadRow struct {
	Payload []byte `db:"payload"`
}

type sessionUsageTotalsParams struct {
	WorkspaceUUID     string
	SessionExternalID string
	ThreadExternalID  string
}

type SessionUsageMapper interface {
	InsertZeroRollup(ctx context.Context, workspaceUUID, sessionUUID string) error
	ReadRollup(ctx context.Context, params sessionUsageTotalsParams) (sessionUsageRollupRow, bool, error)
	SaveRollup(ctx context.Context, workspaceUUID, sessionUUID string, row sessionUsageTotalsRow, milliseconds int64) error
	SumUsageTotals(ctx context.Context, params sessionUsageTotalsParams) (sessionUsageTotalsRow, bool, error)
	SumActiveSeconds(ctx context.Context, params sessionUsageTotalsParams) (float64, error)
	ListSettlementCosts(ctx context.Context, params sessionUsageTotalsParams) ([]settlementCostRow, error)
	SumModelRequestMilliseconds(ctx context.Context, params sessionUsageTotalsParams) (int64, error)
	CountWebSearches(ctx context.Context, query UsageQuery) ([]webSearchDayRow, error)
	ListSessionToolPrices(ctx context.Context, params sessionUsageTotalsParams) ([]toolPriceCountRow, error)
	ListSessionModelPayloads(ctx context.Context, params sessionUsageTotalsParams) ([]sessionModelPayloadRow, error)
}

func usageTotalsParams(workspaceUUID, sessionExternalID, threadExternalID string) sessionUsageTotalsParams {
	return sessionUsageTotalsParams{
		WorkspaceUUID:     workspaceUUID,
		SessionExternalID: sessionExternalID,
		ThreadExternalID:  threadExternalID,
	}
}
