package sessions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxcost"
)

type SandboxCostReader interface {
	SessionCost(ctx context.Context, session db.Session) (sandboxcost.Amount, bool)
	SessionCosts(ctx context.Context, sessions []db.Session) map[string]sandboxcost.Amount
}

type sandboxCostPayload struct {
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	Provisional bool   `json:"provisional"`
	AsOf        string `json:"as_of"`
}

func (h *Handler) WithSandboxCosts(reader SandboxCostReader) *Handler {
	h.sandboxCosts = reader
	return h
}

func (h *Handler) addSandboxCost(ctx context.Context, session db.Session, payload map[string]any) {
	if h.sandboxCosts == nil {
		return
	}
	cost, found := h.sandboxCosts.SessionCost(ctx, session)
	if !found {
		return
	}
	payload["sandbox_cost"] = newSandboxCostPayload(cost)
}

func (h *Handler) addPageSandboxCosts(ctx context.Context, sessions []db.Session, responses []sessionResponse) {
	if h.sandboxCosts == nil || len(sessions) == 0 {
		return
	}
	costs := h.sandboxCosts.SessionCosts(ctx, sessions)
	for index, session := range sessions {
		cost, found := costs[session.UUID]
		if !found {
			continue
		}
		usage, err := withSandboxCost(responses[index].Usage, cost)
		if err != nil {
			h.logger.WarnContext(ctx, "session list sandbox cost skipped", "session_id", session.ExternalID, "error", err)
			continue
		}
		responses[index].Usage = usage
	}
}

func withSandboxCost(usage json.RawMessage, cost sandboxcost.Amount) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(usage, &fields); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(newSandboxCostPayload(cost))
	if err != nil {
		return nil, err
	}
	fields["sandbox_cost"] = encoded
	return json.Marshal(fields)
}

func newSandboxCostPayload(cost sandboxcost.Amount) sandboxCostPayload {
	return sandboxCostPayload{
		Amount:      cost.Amount,
		Currency:    cost.Currency,
		Provisional: cost.Provisional,
		AsOf:        cost.AsOf.UTC().Format(time.RFC3339),
	}
}
