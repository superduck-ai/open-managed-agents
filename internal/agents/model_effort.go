package agents

import (
	"encoding/json"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

type modelEffort struct {
	Type string `json:"type"`
}

func ModelEffortLevel(model json.RawMessage) string {
	if len(model) == 0 || httpapi.IsJSONNull(model) {
		return ""
	}
	var modelID string
	if json.Unmarshal(model, &modelID) == nil {
		return ""
	}
	var object struct {
		Effort json.RawMessage `json:"effort"`
	}
	if json.Unmarshal(model, &object) != nil {
		return ""
	}
	effort, err := normalizeModelEffort(object.Effort)
	if err != nil || effort == nil {
		return ""
	}
	return effort.Type
}

func SnapshotModelEffort(snapshot json.RawMessage) string {
	var body struct {
		Model json.RawMessage `json:"model"`
	}
	if len(snapshot) == 0 || json.Unmarshal(snapshot, &body) != nil {
		return ""
	}
	return ModelEffortLevel(body.Model)
}

func RejectUnsupportedModelEffort(capabilities *modelcaps.Store, upstreamModelID, backend, level string) error {
	if level == "" {
		return nil
	}
	if !modelcaps.ValidEffortLevel(level) {
		return errInvalidModelEffort
	}
	resolution := llmproviders.ResolveModelEffort(upstreamModelID, backend, capabilities)
	if resolution.Allows(level) {
		return nil
	}
	return unsupportedModelEffortError(resolution.Levels)
}

func normalizeModelEffort(raw json.RawMessage) (*modelEffort, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return nil, nil
	}
	var value modelEffort
	if json.Unmarshal(raw, &value.Type) != nil {
		if json.Unmarshal(raw, &value) != nil {
			return nil, errInvalidModelEffort
		}
	}
	switch value.Type {
	case "low", "medium", "high", "xhigh", "max":
		return &value, nil
	default:
		return nil, errInvalidModelEffort
	}
}
