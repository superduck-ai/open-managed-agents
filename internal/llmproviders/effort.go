package llmproviders

import (
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

const (
	EffortStatusSupported = "supported"
	EffortStatusUnknown   = "unknown"
)

type EffortResolution struct {
	Status string   `json:"status"`
	Levels []string `json:"levels,omitempty"`
}

func ResolveModelEffort(upstreamModelID, backend string, capabilities *modelcaps.Store) EffortResolution {
	return ResolveModelEffortFromSnapshot(upstreamModelID, backend, capabilities.Snapshot())
}

func ResolveModelEffortFromSnapshot(upstreamModelID, backend string, capabilities modelcaps.Snapshot) EffortResolution {
	if ValidBackend(backend) {
		if levels := capabilities.EffortsFor(upstreamModelID, backend); len(levels) > 0 {
			return EffortResolution{
				Status: EffortStatusSupported,
				Levels: levels,
			}
		}
	}
	return EffortResolution{Status: EffortStatusUnknown}
}

func (r EffortResolution) AllowedLevels() []string {
	if r.Status == EffortStatusSupported && len(r.Levels) > 0 {
		return slices.Clone(r.Levels)
	}
	return modelcaps.AllEffortLevels()
}

func (r EffortResolution) Allows(level string) bool {
	if level == "" {
		return true
	}
	if !modelcaps.ValidEffortLevel(level) {
		return false
	}
	if r.Status == EffortStatusSupported && len(r.Levels) > 0 {
		return slices.Contains(r.Levels, level)
	}
	return true
}
