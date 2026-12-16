package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/yourbatis"
)

type sessionUsageEvent struct {
	ProviderCost  *billing.ProviderCost `json:"_provider_cost"`
	PriceSnapshot *billing.ModelPrice   `json:"_model_price"`
	Model         string                `json:"model"`
	Usage         *billing.Usage        `json:"model_usage"`
	LegacyUsage   *billing.Usage        `json:"usage"`
	IsError       bool                  `json:"is_error"`
	Billing       *sessionUsageBilling  `json:"billing"`
}

type sessionUsageBilling struct {
	ListCostMicroCents string `json:"list_cost_micro_cents"`
	ListCost           string `json:"list_cost"`
	Currency           string `json:"currency"`
}

func insertSessionUsageRecord(ctx context.Context, executor yourbatis.Executor, event SessionEvent) error {
	if event.EventType != "span.model_request_end" {
		return nil
	}
	record, err := sessionUsageRecord(event)
	if err != nil {
		return err
	}
	mapper := NewUsageRecordMapper(executor)
	if event.ledgerAttemptUUID != "" {
		return requireTokenWrite(mapper.BindEvent(ctx, event.WorkspaceUUID, event.SessionUUID, event.ledgerAttemptUUID, event.ExternalID, &record))
	}
	return mapper.Insert(ctx, record)
}

func sessionUsageRecord(event SessionEvent) (UsageRecord, error) {
	record := UsageRecord{Finalized: true, OrganizationUUID: event.OrganizationUUID, WorkspaceUUID: event.WorkspaceUUID,
		AttemptID: event.ExternalID, Source: "managed_agents", SessionUUID: new(event.SessionUUID),
		SessionExternalID: event.SessionExternalID, StartedAt: event.CreatedAt, EndedAt: event.CreatedAt,
		Version: "request_cents_v1"}
	var payload sessionUsageEvent
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return UsageRecord{}, fmt.Errorf("decode session usage event: %w", err)
	}
	record.Model = payload.Model
	if payload.ProviderCost != nil {
		record.ProviderCost, _ = json.Marshal(payload.ProviderCost)
	}
	if payload.PriceSnapshot != nil {
		var err error
		record.PriceSnapshot, err = json.Marshal(payload.PriceSnapshot)
		if err != nil {
			return UsageRecord{}, fmt.Errorf("encode session usage price: %w", err)
		}
	}
	usage := payload.Usage
	if usage == nil {
		usage = payload.LegacyUsage
	}
	if usage != nil {
		ApplyUsage(&record, *usage)
		record.Complete = usage.Complete() && !payload.IsError
	}
	if payload.ProviderCost != nil {
		record.ModelCents = new(payload.ProviderCost.USDCents)
	} else if payload.PriceSnapshot != nil {
		calculator := billing.NewCalculator(map[string]billing.ModelPrice{record.Model: *payload.PriceSnapshot})
		if usage != nil {
			if amount, ok := calculator.BudgetRequestAmount(record.Model, usage.Tokens()); ok {
				record.ModelCostUSD = amount
			}
			if usage.InputTokens != nil {
				if cents, ok := calculator.ModelRequestCents(record.Model, usage.Tokens()); ok {
					record.ModelCents = new(cents)
				}
			}
		}
	} else if payload.Billing != nil && payload.Billing.Currency == "USD" && strings.Contains(payload.Billing.ListCost, ".") {
		record.ModelCostUSD = payload.Billing.ListCost
	} else if payload.Billing != nil && payload.Billing.Currency == "USD" {
		cents, err := strconv.ParseInt(payload.Billing.ListCost, 10, 64)
		if err == nil && cents >= 0 {
			record.ModelCents = new(cents)
		}
	}
	return record, nil
}

func modelRequestDollars(raw []byte) *big.Rat {
	var payload sessionUsageEvent
	if json.Unmarshal(raw, &payload) != nil {
		var recorded struct {
			ProviderCost *billing.ProviderCost `json:"_provider_cost"`
			Billing      *sessionUsageBilling  `json:"billing"`
		}
		if json.Unmarshal(raw, &recorded) != nil {
			return new(big.Rat)
		}
		payload = sessionUsageEvent{ProviderCost: recorded.ProviderCost, Billing: recorded.Billing}
	}
	if payload.ProviderCost != nil && payload.ProviderCost.USDCents >= 0 {
		return new(big.Rat).SetFrac64(payload.ProviderCost.USDCents, 100)
	}
	usage := payload.Usage
	if usage == nil {
		usage = payload.LegacyUsage
	}
	if payload.Billing != nil && payload.Billing.Currency == "USD" && payload.Billing.ListCostMicroCents != "" {
		if amount, ok := new(big.Rat).SetString(payload.Billing.ListCostMicroCents); ok && amount.Sign() >= 0 {
			return amount.Quo(amount, big.NewRat(100*billing.MicroCentsPerCent, 1))
		}
	}
	if payload.Billing != nil && payload.Billing.Currency == "USD" && strings.Contains(payload.Billing.ListCost, ".") {
		if dollars, ok := new(big.Rat).SetString(payload.Billing.ListCost); ok && dollars.Sign() >= 0 {
			return dollars
		}
	}
	if payload.PriceSnapshot != nil && usage != nil {
		if dollars, ok := payload.PriceSnapshot.BudgetDollars(usage.Tokens()); ok {
			return dollars
		}
	}
	if payload.Billing == nil || payload.Billing.Currency != "USD" || strings.Contains(payload.Billing.ListCost, ".") {
		return new(big.Rat)
	}
	cents, err := strconv.ParseInt(payload.Billing.ListCost, 10, 64)
	if err != nil || cents <= 0 {
		return new(big.Rat)
	}
	return new(big.Rat).SetFrac64(cents, 100)
}

func ApplyUsage(record *UsageRecord, usage billing.Usage) {
	tokens := usage.Tokens()
	record.InputTokens, record.OutputTokens = tokens.InputTokens, tokens.OutputTokens
	record.CacheReadTokens, record.CacheWriteTokens = tokens.CacheReadInputTokens, tokens.CacheCreationInputTokens
	if usage.CacheCreation != nil {
		record.CacheWrite5mTokens = billing.UsageCount(usage.CacheCreation.FiveMinutes)
		record.CacheWrite1hTokens = billing.UsageCount(usage.CacheCreation.OneHour)
	}
}
