package agents

import (
	"encoding/json"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

type modelEffort struct {
	Type string `json:"type"`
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

func modelRawHasEffortField(raw json.RawMessage) bool {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	_, ok := fields["effort"]
	return ok
}

func retainEffortOnSameModelUpdate(currentRaw, requestRaw json.RawMessage, next normalizedAgentModel) normalizedAgentModel {
	if modelRawHasEffortField(requestRaw) {
		return next
	}
	current, err := normalizeModel(currentRaw)
	if err != nil || current.ID != next.ID || current.Effort == nil {
		return next
	}
	effortCopy := *current.Effort
	next.Effort = &effortCopy
	return next
}
