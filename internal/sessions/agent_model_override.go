package sessions

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/agents"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

type sessionAgentReference struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Version    *int            `json:"version"`
	Model      json.RawMessage `json:"model"`
	System     json.RawMessage `json:"system"`
	Tools      json.RawMessage `json:"tools"`
	MCPServers json.RawMessage `json:"mcp_servers"`
	Skills     json.RawMessage `json:"skills"`
}

func (a sessionAgentReference) validateType() error {
	switch a.Type {
	case "", "agent", "agent_with_overrides":
		return nil
	default:
		return errInvalidSessionAgentType
	}
}

func (h *Handler) applySessionModelOverride(r *http.Request, principal auth.Principal, agent db.Agent, raw json.RawMessage) (db.Agent, error) {
	if len(raw) == 0 {
		return agent, nil
	}
	var selected llmproviders.CatalogModel
	model, err := agents.NormalizeSessionModelOverride(raw, func(modelID string) (string, error) {
		found, lookupErr := llmproviders.LookupConfiguredModel(
			r.Context(),
			h.db,
			principal.OrganizationUUID,
			modelID,
		)
		switch {
		case errors.Is(lookupErr, llmproviders.ErrModelNotConfigured):
			return "", errSessionOverrideModelNotConfigured
		case errors.Is(lookupErr, llmproviders.ErrAmbiguousModel):
			return "", lookupErr
		case lookupErr != nil:
			return "", errSessionOverrideModelsUnavailable
		}
		selected = found
		return found.QualifiedModelID(), nil
	})
	if err != nil {
		return db.Agent{}, err
	}
	if err := agents.RejectUnsupportedModelEffort(
		h.modelCapabilities,
		selected.UpstreamModelID,
		selected.Provider.APIBackend,
		agents.ModelEffortLevel(model),
	); err != nil {
		return db.Agent{}, err
	}
	agent.Model = model
	return agent, nil
}
