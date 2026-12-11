package subagent

import (
	"encoding/json"
	"slices"
	"strings"
)

const (
	RootAgentName          = "lead"
	DefaultMaxPromptBytes  = 512 << 10
	DefaultMaxDescBytes    = 256
	DefaultMaxResultBytes  = 64 << 10
	DefaultMaxAgentNameLen = 32
)

type Registry struct {
	providers map[string]Provider
}

func NewRegistry(providers ...Provider) (*Registry, error) {
	reg := &Registry{
		providers: make(map[string]Provider, len(providers)),
	}
	for _, provider := range providers {
		if err := reg.Register(provider); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

func (r *Registry) Register(provider Provider) error {
	if provider == nil || provider.Name() == "" {
		return NewError(ErrCodeUnsupportedCapability, "subagent provider requires a non-empty name")
	}
	if r.providers == nil {
		r.providers = make(map[string]Provider)
	}
	name := provider.Name()
	if _, exists := r.providers[name]; exists {
		return Errorf(ErrCodeDuplicateProvider, "subagent provider %q is already registered", name)
	}
	r.providers[name] = provider
	return nil
}

func (r *Registry) Get(name string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	provider, ok := r.providers[name]
	return provider, ok
}

func (r *Registry) Require(name string) (Provider, error) {
	provider, ok := r.Get(name)
	if !ok {
		return nil, Errorf(ErrCodeNoProvider, "no subagent provider registered for %q", name)
	}
	return provider, nil
}

func AssertCapabilities(provider Provider, required Capabilities) error {
	if provider == nil {
		return NewError(ErrCodeNoProvider, "subagent provider is required")
	}
	caps := provider.Capabilities()
	if required.AgentPreset && (!caps.AgentPreset || provider.InheritsParentContext()) {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support independent agent preset selection", provider.Name())
	}
	if required.AgentOptions && !caps.AgentOptions {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support child agent options", provider.Name())
	}
	if required.OutputSchema && !caps.OutputSchema {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support output schema", provider.Name())
	}
	if required.DepthLimit && !caps.DepthLimit {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support depth limits", provider.Name())
	}
	if required.Steering && !caps.Steering {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support steering", provider.Name())
	}
	if required.Interrupt && !caps.Interrupt {
		return Errorf(ErrCodeUnsupportedCapability, "subagent provider %q does not support interruption", provider.Name())
	}
	return nil
}

func CheckDepth(current int, maxDepth *int) error {
	if current < 0 {
		return NewError(ErrCodeInvalidDepth, "current delegation depth must be non-negative")
	}
	if maxDepth == nil {
		return nil
	}
	if *maxDepth < 0 {
		return NewError(ErrCodeInvalidDepth, "maximum delegation depth must be non-negative")
	}
	if current+1 > *maxDepth {
		return Errorf(ErrCodeDepthExceeded, "subagent delegation depth %d exceeds maximum depth %d", current+1, *maxDepth)
	}
	return nil
}

func ValidatePrompt(text string, maxBytes int) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxPromptBytes
	}
	if strings.TrimSpace(text) == "" || len(text) > maxBytes || strings.ContainsRune(text, 0) {
		return Errorf(ErrCodeInvalidArguments, "prompt must be non-empty, contain no NUL bytes, and be at most %d bytes", maxBytes)
	}
	return nil
}

func ValidateDescription(text string, maxBytes int) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDescBytes
	}
	if len(text) > maxBytes || strings.ContainsRune(text, 0) {
		return Errorf(ErrCodeInvalidArguments, "description must contain no NUL bytes and be at most %d bytes", maxBytes)
	}
	return nil
}

func ValidateAgentName(name string) error {
	if len(name) == 0 || len(name) > DefaultMaxAgentNameLen || name == RootAgentName {
		return Errorf(ErrCodeInvalidAgentName, "agent name %q must be 1-%d lowercase letters, digits, or hyphens starting with a letter, other than %q", name, DefaultMaxAgentNameLen, RootAgentName)
	}
	first := name[0]
	if first < 'a' || first > 'z' {
		return Errorf(ErrCodeInvalidAgentName, "agent name %q must start with a lowercase letter", name)
	}
	for i := 1; i < len(name); i++ {
		ch := name[i]
		isLower := ch >= 'a' && ch <= 'z'
		isDigit := ch >= '0' && ch <= '9'
		if !isLower && !isDigit && ch != '-' {
			return Errorf(ErrCodeInvalidAgentName, "agent name %q may only contain lowercase letters, digits, and hyphens", name)
		}
	}
	return nil
}

type PresetSelection struct {
	allowInline bool
	allowedIDs  []string
	choices     []PresetSummary
	catalog     PresetCatalog
}

func NewPresetSelection(allowInline bool, allowedIDs []string, catalog PresetCatalog) (*PresetSelection, error) {
	if len(allowedIDs) > 0 {
		if catalog == nil {
			return nil, NewError(ErrCodePresetSelectionDisabled, "preset catalog is required when allowed presets are configured")
		}
		seen := make(map[string]struct{}, len(allowedIDs))
		choices := make([]PresetSummary, 0, len(allowedIDs))
		for _, id := range allowedIDs {
			if id == "" {
				return nil, NewError(ErrCodeInvalidArguments, "allowed preset id must not be empty")
			}
			if _, dup := seen[id]; dup {
				return nil, Errorf(ErrCodeInvalidArguments, "duplicate allowed preset %q", id)
			}
			seen[id] = struct{}{}
			summary, _, ok := catalog.ResolvePreset(id)
			if !ok {
				return nil, Errorf(ErrCodePresetNotAllowed, "unknown preset %q in allowlist", id)
			}
			choices = append(choices, summary)
		}
		return &PresetSelection{
			allowInline: allowInline,
			allowedIDs:  slices.Clone(allowedIDs),
			choices:     choices,
			catalog:     catalog,
		}, nil
	}
	var choices []PresetSummary
	if catalog != nil {
		choices = catalog.ListPresets()
	}
	allowed := make([]string, 0, len(choices))
	for _, item := range choices {
		allowed = append(allowed, item.ID)
	}
	return &PresetSelection{
		allowInline: allowInline,
		allowedIDs:  allowed,
		choices:     choices,
		catalog:     catalog,
	}, nil
}

func (s *PresetSelection) AllowInline() bool {
	if s == nil {
		return true
	}
	return s.allowInline
}

func (s *PresetSelection) Choices() []PresetSummary {
	if s == nil {
		return nil
	}
	return slices.Clone(s.choices)
}

func (s *PresetSelection) ChoiceIDs() []string {
	if s == nil || len(s.allowedIDs) == 0 {
		return nil
	}
	return slices.Clone(s.allowedIDs)
}

func (s *PresetSelection) Resolve(presetID string) (PresetSummary, json.RawMessage, bool, error) {
	if presetID == "" {
		if s != nil && !s.allowInline {
			return PresetSummary{}, nil, false, NewError(ErrCodeInlineDisabled, "Choose a configured agent_preset.")
		}
		return PresetSummary{}, nil, true, nil
	}
	if s == nil || s.catalog == nil || len(s.allowedIDs) == 0 {
		return PresetSummary{}, nil, false, NewError(ErrCodePresetSelectionDisabled, "Unknown subagent preset.")
	}
	if !slices.Contains(s.allowedIDs, presetID) {
		return PresetSummary{}, nil, false, NewError(ErrCodePresetNotAllowed, "Unknown subagent preset.")
	}
	summary, opaque, ok := s.catalog.ResolvePreset(presetID)
	if !ok {
		return PresetSummary{}, nil, false, NewError(ErrCodePresetNotAllowed, "Unknown subagent preset.")
	}
	return summary, slices.Clone(opaque), false, nil
}
