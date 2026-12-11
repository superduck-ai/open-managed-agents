package preset

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

var (
	ErrInvalidPreset   = errors.New("invalid agent preset")
	ErrDuplicatePreset = errors.New("duplicate agent preset")
	ErrPresetNotFound  = errors.New("agent preset not found")
)

type Definition struct {
	ID              string
	Name            string
	Description     string
	Order           int
	Model           string
	Effort          string
	SystemPrompt    string
	ToolRestriction *harness.ToolRestriction
	Opaque          json.RawMessage
}

func cloneDefinition(def Definition) Definition {
	cloned := def
	if def.ToolRestriction != nil {
		cloned.ToolRestriction = &harness.ToolRestriction{
			Allow: slices.Clone(def.ToolRestriction.Allow),
			Deny:  slices.Clone(def.ToolRestriction.Deny),
		}
	}
	cloned.Opaque = slices.Clone(def.Opaque)
	return cloned
}

type Registry struct {
	byID  map[string]Definition
	order []string
}

func NewRegistry(defs ...Definition) (*Registry, error) {
	reg := &Registry{
		byID: make(map[string]Definition, len(defs)),
	}
	for _, def := range defs {
		if err := reg.Register(def); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

func (r *Registry) Register(def Definition) error {
	if def.ID == "" {
		return fmt.Errorf("%w: preset id is required", ErrInvalidPreset)
	}
	if len(def.Opaque) > 0 && !json.Valid(def.Opaque) {
		return fmt.Errorf("%w: preset %q opaque payload is invalid JSON", ErrInvalidPreset, def.ID)
	}
	if _, exists := r.byID[def.ID]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicatePreset, def.ID)
	}
	if def.Name == "" {
		def.Name = def.ID
	}
	if r.byID == nil {
		r.byID = make(map[string]Definition)
	}
	r.byID[def.ID] = cloneDefinition(def)
	r.order = append(r.order, def.ID)
	return nil
}

func (r *Registry) Get(id string) (Definition, bool) {
	if r == nil {
		return Definition{}, false
	}
	def, ok := r.byID[id]
	if !ok {
		return Definition{}, false
	}
	return cloneDefinition(def), true
}

func (r *Registry) Resolve(id string) (Definition, error) {
	def, ok := r.Get(id)
	if !ok {
		return Definition{}, fmt.Errorf("%w: %q", ErrPresetNotFound, id)
	}
	return def, nil
}

func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	return len(r.byID)
}

func (r *Registry) List() []Definition {
	if r == nil || len(r.byID) == 0 {
		return nil
	}
	out := make([]Definition, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, cloneDefinition(r.byID[id]))
	}
	slices.SortStableFunc(out, func(left, right Definition) int {
		if diff := cmp.Compare(left.Order, right.Order); diff != 0 {
			return diff
		}
		return cmp.Compare(left.ID, right.ID)
	})
	return out
}

func (r *Registry) ValidateAllowlist(ids []string) error {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			return fmt.Errorf("%w: allowlist preset id is required", ErrInvalidPreset)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: duplicate allowlist preset %q", ErrDuplicatePreset, id)
		}
		seen[id] = struct{}{}
		if _, ok := r.Get(id); !ok {
			return fmt.Errorf("%w: %q", ErrPresetNotFound, id)
		}
	}
	return nil
}
