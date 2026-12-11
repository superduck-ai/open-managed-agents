package tools

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type registryVisitKey struct{}

type Registry struct {
	mu           sync.RWMutex
	parent       *Registry
	restrictions []harness.ToolRestriction
	entries      []harness.ToolDefinition
	includes     []ToolSource
	toolOrder    []string
}

func NewRegistry() *Registry {
	return &Registry{}
}

func (r *Registry) Derive(restrictions ...harness.ToolRestriction) *Registry {
	cloned := make([]harness.ToolRestriction, len(restrictions))
	for i, restriction := range restrictions {
		cloned[i] = harness.ToolRestriction{
			Allow: slices.Clone(restriction.Allow),
			Deny:  slices.Clone(restriction.Deny),
		}
	}
	return &Registry{
		parent:       r,
		restrictions: cloned,
	}
}

func (r *Registry) SetToolOrder(order []string) error {
	if err := harness.ValidateToolOrder(order); err != nil {
		return WrapError(ErrCodeInvalidComposition, err.Error(), err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolOrder = slices.Clone(order)
	return nil
}

func (r *Registry) ToolOrder() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	order := slices.Clone(r.toolOrder)
	parent := r.parent
	r.mu.RUnlock()
	if order != nil {
		return order
	}
	return parent.ToolOrder()
}

func (r *Registry) Register(def harness.ToolDefinition) error {
	normalized, err := normalizeToolDefinition(def)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.entries, func(existing harness.ToolDefinition) bool { return existing.Name == normalized.Name }) {
		return Errorf(ErrCodeInvalidComposition, "duplicate tool %q in registry scope", normalized.Name)
	}
	r.entries = append(r.entries, normalized)
	return nil
}

func (r *Registry) Include(source ToolSource) error {
	if source == nil {
		return NewError(ErrCodeInvalidComposition, "tool source must not be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.includes = append(r.includes, source)
	return nil
}

func (r *Registry) Get(ctx context.Context, name string) (harness.ToolDefinition, bool, error) {
	return r.Resolve(ctx, name)
}

func (r *Registry) List(ctx context.Context) ([]harness.ToolDefinition, error) {
	return r.ResolveAll(ctx)
}

func (r *Registry) Resolve(ctx context.Context, name string) (harness.ToolDefinition, bool, error) {
	if r == nil {
		return harness.ToolDefinition{}, false, nil
	}
	nextCtx, err := enterRegistry(ctx, r)
	if err != nil {
		return harness.ToolDefinition{}, false, err
	}
	r.mu.RLock()
	parent := r.parent
	restrictions := slices.Clone(r.restrictions)
	entries := slices.Clone(r.entries)
	includes := slices.Clone(r.includes)
	r.mu.RUnlock()

	var ownDef harness.ToolDefinition
	ownFound := false
	for _, entry := range entries {
		if entry.Name == name {
			ownDef = entry
			ownFound = true
			break
		}
	}
	for _, src := range includes {
		candidate, ok, err := src.Get(nextCtx, name)
		if err != nil {
			return harness.ToolDefinition{}, false, err
		}
		if !ok {
			continue
		}
		normalized, err := normalizeToolDefinition(candidate)
		if err != nil {
			return harness.ToolDefinition{}, false, err
		}
		if ownFound {
			return harness.ToolDefinition{}, false, Errorf(ErrCodeInvalidComposition, "conflicting definitions for tool %q in scope", name)
		}
		ownDef = normalized
		ownFound = true
	}
	if ownFound {
		return ownDef, true, nil
	}
	if parent == nil || !restrictionsPermit(restrictions, name) {
		return harness.ToolDefinition{}, false, nil
	}
	return parent.Resolve(nextCtx, name)
}

func (r *Registry) ResolveAll(ctx context.Context) ([]harness.ToolDefinition, error) {
	if r == nil {
		return nil, nil
	}
	nextCtx, err := enterRegistry(ctx, r)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	parent := r.parent
	restrictions := slices.Clone(r.restrictions)
	entries := slices.Clone(r.entries)
	includes := slices.Clone(r.includes)
	r.mu.RUnlock()

	var resolved []harness.ToolDefinition
	indexByName := make(map[string]int)
	if parent != nil {
		inherited, err := parent.ResolveAll(nextCtx)
		if err != nil {
			return nil, err
		}
		for _, def := range inherited {
			if restrictionsPermit(restrictions, def.Name) {
				indexByName[def.Name] = len(resolved)
				resolved = append(resolved, def)
			}
		}
	}

	ownSeen := make(map[string]struct{}, len(entries))
	for _, def := range entries {
		ownSeen[def.Name] = struct{}{}
		if idx, exists := indexByName[def.Name]; exists {
			resolved[idx] = def
			continue
		}
		indexByName[def.Name] = len(resolved)
		resolved = append(resolved, def)
	}

	for _, src := range includes {
		items, err := src.List(nextCtx)
		if err != nil {
			return nil, err
		}
		for _, raw := range items {
			def, err := normalizeToolDefinition(raw)
			if err != nil {
				return nil, err
			}
			if _, conflict := ownSeen[def.Name]; conflict {
				return nil, Errorf(ErrCodeInvalidComposition, "conflicting definitions for tool %q in scope", def.Name)
			}
			ownSeen[def.Name] = struct{}{}
			if idx, exists := indexByName[def.Name]; exists {
				resolved[idx] = def
				continue
			}
			indexByName[def.Name] = len(resolved)
			resolved = append(resolved, def)
		}
	}
	return resolved, nil
}

func (r *Registry) Snapshot(ctx context.Context) (*harness.ToolStep, error) {
	defs, err := r.ResolveAll(ctx)
	if err != nil {
		return nil, err
	}
	step, err := harness.NewToolStep(defs, r.ToolOrder())
	if err != nil {
		return nil, WrapError(ErrCodeInvalidComposition, err.Error(), err)
	}
	return step, nil
}

func enterRegistry(ctx context.Context, r *Registry) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	visited, _ := ctx.Value(registryVisitKey{}).(map[*Registry]struct{})
	if _, seen := visited[r]; seen {
		return nil, NewError(ErrCodeInvalidComposition, "tool registry inclusion cycle detected")
	}
	r.mu.RLock()
	hasLinks := r.parent != nil || len(r.includes) > 0
	r.mu.RUnlock()
	if !hasLinks {
		return ctx, nil
	}
	next := make(map[*Registry]struct{}, len(visited)+1)
	maps.Copy(next, visited)
	next[r] = struct{}{}
	return context.WithValue(ctx, registryVisitKey{}, next), nil
}

func normalizeToolDefinition(def harness.ToolDefinition) (harness.ToolDefinition, error) {
	if def.Name == "" {
		return harness.ToolDefinition{}, NewError(ErrCodeInvalidComposition, "tool name is required")
	}
	if def.Name == harness.ToolOrderRest {
		return harness.ToolDefinition{}, Errorf(ErrCodeInvalidComposition, "tool name %q is reserved", harness.ToolOrderRest)
	}
	if len(def.InputSchema) > 0 && !json.Valid(def.InputSchema) {
		return harness.ToolDefinition{}, Errorf(ErrCodeInvalidComposition, "tool %q has invalid JSON input schema", def.Name)
	}
	if def.Pool != "" && !validPool(def.Pool) {
		return harness.ToolDefinition{}, Errorf(ErrCodeInvalidComposition, "tool %q has unsupported pool %q", def.Name, def.Pool)
	}
	if def.Pool == "" {
		def.Pool = harness.ToolPoolBuiltin
	}
	def.InputSchema = slices.Clone(def.InputSchema)
	return def, nil
}

func validPool(pool harness.ToolPool) bool {
	switch pool {
	case harness.ToolPoolBuiltin, harness.ToolPoolSandbox, harness.ToolPoolMCP, harness.ToolPoolControl, harness.ToolPoolHost:
		return true
	default:
		return false
	}
}

func restrictionsPermit(restrictions []harness.ToolRestriction, name string) bool {
	for _, restriction := range restrictions {
		if len(restriction.Allow) > 0 && !slices.Contains(restriction.Allow, name) {
			return false
		}
		if slices.Contains(restriction.Deny, name) {
			return false
		}
	}
	return true
}

type staticSource struct {
	defs   []harness.ToolDefinition
	byName map[string]harness.ToolDefinition
}

func StaticSource(defs ...harness.ToolDefinition) ToolSource {
	copied := make([]harness.ToolDefinition, len(defs))
	byName := make(map[string]harness.ToolDefinition, len(defs))
	for i, def := range defs {
		def.InputSchema = slices.Clone(def.InputSchema)
		copied[i] = def
		byName[def.Name] = def
	}
	return &staticSource{defs: copied, byName: byName}
}

func (s *staticSource) Get(_ context.Context, name string) (harness.ToolDefinition, bool, error) {
	def, ok := s.byName[name]
	return def, ok, nil
}

func (s *staticSource) List(_ context.Context) ([]harness.ToolDefinition, error) {
	return slices.Clone(s.defs), nil
}

type funcSource struct {
	list func(ctx context.Context) ([]harness.ToolDefinition, error)
}

func FuncSource(list func(ctx context.Context) ([]harness.ToolDefinition, error)) ToolSource {
	return funcSource{list: list}
}

func (s funcSource) Get(ctx context.Context, name string) (harness.ToolDefinition, bool, error) {
	if s.list == nil {
		return harness.ToolDefinition{}, false, nil
	}
	defs, err := s.list(ctx)
	if err != nil {
		return harness.ToolDefinition{}, false, err
	}
	for _, def := range defs {
		if def.Name == name {
			return def, true, nil
		}
	}
	return harness.ToolDefinition{}, false, nil
}

func (s funcSource) List(ctx context.Context) ([]harness.ToolDefinition, error) {
	if s.list == nil {
		return nil, nil
	}
	return s.list(ctx)
}

func CoreRegistrySource(reg *harness.ToolRegistry) ToolSource {
	return funcSource{
		list: func(context.Context) ([]harness.ToolDefinition, error) {
			if reg == nil {
				return nil, nil
			}
			return reg.Definitions(), nil
		},
	}
}
