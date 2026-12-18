// Package billing implements list-price metering for session budgets.
//
// 方案A: no ledger tables. Model request cost is computed when the platform
// synthesizes span.model_request_end and stored on the event payload as a
// Session usage list_cost is a USD amount with 6 decimal places. It sums each
// model request from its price snapshot, each tool call from its recorded
// rate, and the frozen runtime_cost_usd. The budget cap stays integer cents.
package billing

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	CurrencyUSD = "USD"

	WebSearchCentsPerRequest = 1
	ActiveTimeCentsPerHour   = 8
)

// Budget is a parsed session/deployment budget:
// {"type":"limit","max_list_cost":{"amount":"2500","currency":"USD"}}.
type Budget struct {
	Type        string     `json:"type"`
	MaxListCost CostAmount `json:"max_list_cost"`
}

// CostAmount is an integer-cent money value with an ISO-4217 currency code.
type CostAmount struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// MarshalJSON renders the CMA wire shape with the amount as a string.
func (a CostAmount) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{
		"amount":   strconv.FormatInt(a.Amount, 10),
		"currency": a.Currency,
	})
}

// ParseBudget validates and parses a raw budget object. The amount must be an
// integer number of cents without decimals or leading zeros, greater than
// zero; USD is the only supported currency.
func ParseBudget(raw json.RawMessage) (Budget, error) {
	var wire struct {
		Type        string `json:"type"`
		MaxListCost *struct {
			Amount   *string `json:"amount"`
			Currency string  `json:"currency"`
		} `json:"max_list_cost"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Budget{}, fmt.Errorf("budget must be an object")
	}
	if wire.Type != "limit" {
		return Budget{}, fmt.Errorf("budget.type must be \"limit\"")
	}
	if wire.MaxListCost == nil || wire.MaxListCost.Amount == nil {
		return Budget{}, fmt.Errorf("budget.max_list_cost.amount is required")
	}
	amount, err := ParseCentsAmount(*wire.MaxListCost.Amount)
	if err != nil {
		return Budget{}, fmt.Errorf("budget.max_list_cost.%v", err)
	}
	currency := strings.TrimSpace(wire.MaxListCost.Currency)
	if currency == "" {
		currency = CurrencyUSD
	}
	if currency != CurrencyUSD {
		return Budget{}, fmt.Errorf("budget.max_list_cost.currency must be USD")
	}
	return Budget{Type: "limit", MaxListCost: CostAmount{Amount: amount, Currency: CurrencyUSD}}, nil
}

// ParseCentsAmount parses an integer-cent string amount: no sign, no decimals,
// no leading zeros, strictly positive.
func ParseCentsAmount(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("amount is required")
	}
	if value[0] == '-' || value[0] == '+' {
		return 0, fmt.Errorf("amount must be a positive integer number of cents")
	}
	if strings.ContainsAny(value, ".eE") {
		return 0, fmt.Errorf("amount must be an integer number of cents")
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, fmt.Errorf("amount must not contain leading zeros")
	}
	amount, err := strconv.ParseInt(value, 10, 64)
	if err != nil || amount <= 0 {
		return 0, fmt.Errorf("amount must be a positive integer number of cents")
	}
	return amount, nil
}

// ModelPrice 保存每百万 Token 的原币价格和美元换算快照。
type ModelPrice struct {
	FetchedAt      time.Time       `json:"fetched_at,omitzero" yaml:"-"`
	SourceCurrency string          `json:"source_currency,omitempty" yaml:"-"`
	ExchangeRate   string          `json:"exchange_rate,omitempty" yaml:"-"`
	Source         string          `json:"source,omitempty" yaml:"-"`
	SourceModel    string          `json:"source_model,omitempty" yaml:"-"`
	PricedAt       time.Time       `json:"priced_at,omitzero" yaml:"-"`
	Overrides      []PriceOverride `json:"overrides,omitempty" yaml:"-"`
	Rates          *Rates          `json:"rates,omitempty" yaml:"-"`
	Version        string          `json:"version,omitempty" yaml:"-"`
	ProviderUUID   string          `json:"provider_uuid,omitempty" yaml:"-"`
}

// Calculator prices model requests from configured list prices.
type Calculator struct {
	ResponseCosts map[string]ResponseCostRule
	loader        PriceLoader
	Models        map[string]ModelPrice
}

// NewCalculator builds a calculator from configuration prices keyed by model
// name. A nil/empty config yields a calculator with no priced models.
func NewCalculator(prices map[string]ModelPrice) *Calculator {
	models := make(map[string]ModelPrice, len(prices))
	for name, price := range prices {
		models[strings.TrimSpace(name)] = price
	}
	return &Calculator{Models: models}
}

// HasModel reports whether the model has a configured list price.
func (c *Calculator) HasModel(model string) bool {
	if c == nil {
		return false
	}
	price, ok := c.Models[normalizeModelName(model)]
	return ok && (price.Rates != nil && price.Rates.Input != nil && price.Rates.Output != nil)
}

// UnpricedModels returns the sorted subset of models without a list price.
func (c *Calculator) UnpricedModels(models []string) []string {
	if c == nil {
		return append([]string{}, models...)
	}
	missing := make([]string, 0)
	for _, model := range models {
		if !c.HasModel(model) {
			missing = append(missing, model)
		}
	}
	sort.Strings(missing)
	return missing
}

type TokenUsage struct {
	InputTokens              int64
	OutputTokens             int64
	CacheReadInputTokens     int64
	CacheCreationInputTokens int64
	CacheWrite5mTokens       int64
	CacheWrite1hTokens       int64
}

func (c *Calculator) ModelRequestCents(model string, usage TokenUsage) (cents int64, ok bool) {
	return c.modelRequestCents(model, usage, false)
}

const MicroCentsPerCent int64 = 1_000_000

func (c *Calculator) BudgetRequestCents(model string, usage TokenUsage) (cents int64, ok bool) {
	return c.modelRequestCents(model, usage, true)
}

func (c *Calculator) BudgetRequestMicroCents(model string, usage TokenUsage) (microCents int64, ok bool) {
	if c == nil {
		return 0, false
	}
	price, priced := c.Models[normalizeModelName(model)]
	if !priced || price.Rates == nil {
		return 0, false
	}
	rates := price.effectiveRates(usage).fillMissingCacheRates()
	return rates.costMicroCents(usage, price.ExchangeRate)
}

func RoundMicroCentsToCents(microCents int64) int64 {
	if microCents <= 0 {
		return 0
	}
	return (microCents + MicroCentsPerCent/2) / MicroCentsPerCent
}

func MeteringMicroCents(webSearchRequests int64, activeSeconds float64) int64 {
	activeMicroCents := int64(math.Round(activeSeconds / 3600 * ActiveTimeCentsPerHour * float64(MicroCentsPerCent)))
	return webSearchRequests*WebSearchCentsPerRequest*MicroCentsPerCent + activeMicroCents
}

func TotalListCostMicroCents(modelMicroCents, webSearchRequests int64, activeSeconds float64) int64 {
	return modelMicroCents + MeteringMicroCents(webSearchRequests, activeSeconds)
}

func TotalDisplayListCostCents(modelMicroCents, webSearchRequests int64, activeSeconds float64) int64 {
	return RoundMicroCentsToCents(TotalListCostMicroCents(modelMicroCents, webSearchRequests, activeSeconds))
}

func BudgetLimitMicroCents(limitCents int64) int64 {
	return limitCents * MicroCentsPerCent
}

func (c *Calculator) BudgetRequestAmount(model string, usage TokenUsage) (string, bool) {
	if c == nil {
		return "", false
	}
	price, priced := c.Models[normalizeModelName(model)]
	if !priced {
		return "", false
	}
	dollars, ok := price.BudgetDollars(usage)
	if !ok {
		return "", false
	}
	return FormatDollars(dollars), true
}

func (p ModelPrice) TokenDollars(usage TokenUsage) (*big.Rat, bool) {
	return p.dollars(usage, false)
}

func (p ModelPrice) BudgetDollars(usage TokenUsage) (*big.Rat, bool) {
	return p.dollars(usage, true)
}

func (p ModelPrice) dollars(usage TokenUsage, fillMissingCache bool) (*big.Rat, bool) {
	if p.Rates == nil {
		return nil, false
	}
	rates := p.effectiveRates(usage)
	if fillMissingCache {
		rates = rates.fillMissingCacheRates()
	}
	cents, ok := rates.cents(usage, p.ExchangeRate)
	if !ok {
		return nil, false
	}
	return new(big.Rat).Quo(cents, big.NewRat(100, 1)), true
}

func (c *Calculator) modelRequestCents(model string, usage TokenUsage, fillMissingCache bool) (cents int64, ok bool) {
	if c == nil {
		return 0, false
	}
	price, priced := c.Models[normalizeModelName(model)]
	if !priced || price.Rates == nil {
		return 0, false
	}
	rates := price.effectiveRates(usage)
	if fillMissingCache {
		rates = rates.fillMissingCacheRates()
	}
	return rates.cost(usage, price.ExchangeRate)
}

func MeteringCents(webSearchRequests int64, activeSeconds float64) int64 {
	activeCents := int64(math.Round(activeSeconds / 3600 * ActiveTimeCentsPerHour))
	return webSearchRequests*WebSearchCentsPerRequest + activeCents
}

func TotalListCostCents(modelCents, webSearchRequests int64, activeSeconds float64) int64 {
	return modelCents + MeteringCents(webSearchRequests, activeSeconds)
}

func (r Rates) fillMissingCacheRates() Rates {
	if r.CacheRead == nil {
		r.CacheRead = r.Input
	}
	if r.CacheWrite == nil {
		r.CacheWrite = r.CacheWrite5m
		if r.CacheWrite == nil {
			r.CacheWrite = r.Input
		}
	}
	if r.CacheWrite5m == nil {
		r.CacheWrite5m = r.CacheWrite
	}
	if r.CacheWrite1h == nil {
		r.CacheWrite1h = r.CacheWrite
	}
	return r
}

func (c *Calculator) UnpricedSnapshotModels(snapshot json.RawMessage) []string {
	var agent struct {
		Model json.RawMessage `json:"model"`
	}
	if len(snapshot) == 0 || c == nil || json.Unmarshal(snapshot, &agent) != nil {
		return nil
	}
	var modelID string
	if json.Unmarshal(agent.Model, &modelID) != nil {
		var model struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(agent.Model, &model) != nil {
			return nil
		}
		modelID = model.ID
	}
	if modelID == "" {
		return nil
	}
	return c.UnpricedModels([]string{modelID})
}

func normalizeModelName(model string) string {
	return strings.TrimSpace(model)
}

func RoundDollarsToCents(amount string) int64 {
	if amount == "" {
		return 0
	}
	dollars, ok := new(big.Rat).SetString(amount)
	if !ok || dollars.Sign() <= 0 {
		return 0
	}
	cents := new(big.Rat).Mul(dollars, big.NewRat(100, 1))
	cents.Add(cents, big.NewRat(1, 2))
	return new(big.Int).Quo(cents.Num(), cents.Denom()).Int64()
}
