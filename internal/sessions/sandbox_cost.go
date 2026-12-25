package sessions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sandboxCostPayload struct {
	Amount      string    `json:"amount"`
	Currency    string    `json:"currency"`
	Provisional bool      `json:"provisional"`
	AsOf        time.Time `json:"as_of"`
}

func (h *Handler) usageWithSandboxCost(ctx context.Context, session db.Session, usage json.RawMessage) json.RawMessage {
	if !h.cfg.SandboxCost.Enabled() {
		return usage
	}
	costs, err := h.db.SessionSandboxCosts(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID)
	if err == nil {
		usage, err = withSandboxCost(usage, costs)
	}
	if err != nil {
		h.logger.WarnContext(ctx, "session sandbox cost omitted", "session_id", session.ExternalID, "error", err)
	}
	return usage
}

func withSandboxCost(usage json.RawMessage, costs []db.SandboxCost) (json.RawMessage, error) {
	if len(costs) != 1 {
		return usage, nil
	}
	cost := costs[0]
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(usage, &fields); err != nil {
		return usage, err
	}
	encoded, err := json.Marshal(sandboxCostPayload{
		Amount: cost.Amount, Currency: cost.Currency, Provisional: cost.Provisional, AsOf: cost.AsOf.UTC(),
	})
	if err != nil {
		return usage, err
	}
	fields["sandbox_cost"] = encoded
	return json.Marshal(fields)
}
