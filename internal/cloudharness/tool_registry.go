package cloudharness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
)

const ToolOrderRest = "<unlisted-tools>"

var (
	ErrInvalidToolRegistration = errors.New("invalid tool registration")
	ErrInvalidToolOrder        = errors.New("invalid tool order")
	ErrUnknownTool             = errors.New("unknown tool")
)

type ToolPool string

const (
	ToolPoolBuiltin ToolPool = "builtin"
	ToolPoolSandbox ToolPool = "sandbox"
	ToolPoolMCP     ToolPool = "mcp"
	ToolPoolControl ToolPool = "control"
	ToolPoolHost    ToolPool = "host"
)

type ToolGuidance struct {
	Section string
	Order   int
	Text    string
	Render  func(available []string) string
}

type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type ToolExecution struct {
	ThreadID   ThreadID
	Call       ToolCall
	Pool       ToolPool
	Definition *ToolDefinition
	Step       *ToolStep
}

type ToolExecuteFunc func(ctx context.Context, exec ToolExecution) (ToolResult, error)

type ToolDefinition struct {
	Name              string
	Description       string
	InputSchema       json.RawMessage
	Pool              ToolPool
	Guidance          *ToolGuidance
	IsConcurrencySafe func(arguments string) bool
	Execute           ToolExecuteFunc
}

func (d ToolDefinition) Schema() ToolSchema {
	return ToolSchema{
		Name:        d.Name,
		Description: d.Description,
		InputSchema: slices.Clone(d.InputSchema),
	}
}

func (d ToolDefinition) ConcurrencySafe(arguments string) bool {
	if d.IsConcurrencySafe == nil {
		return false
	}
	return d.IsConcurrencySafe(arguments)
}

type ToolRestriction struct {
	Allow []string
	Deny  []string
}

func (r ToolRestriction) permits(name string) bool {
	if len(r.Allow) > 0 && !slices.Contains(r.Allow, name) {
		return false
	}
	return !slices.Contains(r.Deny, name)
}

type ToolRegistry struct {
	mu           sync.RWMutex
	parent       *ToolRegistry
	restrictions []ToolRestriction
	entries      []ToolDefinition
	toolOrder    []string
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{}
}

func ValidateToolOrder(order []string) error {
	if order == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(order))
	hasRest := false
	for _, name := range order {
		if name == "" {
			return fmt.Errorf("%w: tool order entry must not be empty", ErrInvalidToolOrder)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("%w: duplicate tool order entry %q", ErrInvalidToolOrder, name)
		}
		seen[name] = struct{}{}
		if name == ToolOrderRest {
			hasRest = true
		}
	}
	if !hasRest {
		return fmt.Errorf("%w: tool order must include %q", ErrInvalidToolOrder, ToolOrderRest)
	}
	return nil
}

func ValidateToolOrderAgainst(order []string, knownNames map[string]struct{}) error {
	if err := ValidateToolOrder(order); err != nil {
		return err
	}
	if order == nil {
		return nil
	}
	for _, name := range order {
		if name == ToolOrderRest {
			continue
		}
		if _, ok := knownNames[name]; !ok {
			return fmt.Errorf("%w: unknown tool %q", ErrInvalidToolOrder, name)
		}
	}
	return nil
}

func toolPoolRank(pool ToolPool) int {
	switch pool {
	case ToolPoolSandbox:
		return 0
	case ToolPoolBuiltin:
		return 1
	case ToolPoolHost:
		return 2
	case ToolPoolControl:
		return 3
	case ToolPoolMCP:
		return 4
	default:
		return 5
	}
}

func compareToolDefinitions(left, right ToolDefinition) int {
	if diff := cmp.Compare(toolPoolRank(left.Pool), toolPoolRank(right.Pool)); diff != 0 {
		return diff
	}
	if diff := cmp.Compare(left.Pool, right.Pool); diff != 0 {
		return diff
	}
	return cmp.Compare(left.Name, right.Name)
}

func OrderToolDefinitions(defs []ToolDefinition, order []string) ([]ToolDefinition, error) {
	if err := ValidateToolOrder(order); err != nil {
		return nil, err
	}
	for _, def := range defs {
		if def.Name == ToolOrderRest {
			return nil, fmt.Errorf("%w: tool name %q is reserved", ErrInvalidToolRegistration, ToolOrderRest)
		}
	}
	if order == nil {
		sorted := slices.Clone(defs)
		slices.SortFunc(sorted, compareToolDefinitions)
		return sorted, nil
	}
	byName := make(map[string]ToolDefinition, len(defs))
	for _, def := range defs {
		byName[def.Name] = def
	}
	listed := make(map[string]struct{}, len(order))
	for _, name := range order {
		if name != ToolOrderRest {
			listed[name] = struct{}{}
		}
	}
	var rest []ToolDefinition
	for _, def := range defs {
		if _, ok := listed[def.Name]; !ok {
			rest = append(rest, def)
		}
	}
	slices.SortFunc(rest, compareToolDefinitions)
	ordered := make([]ToolDefinition, 0, len(defs))
	for _, name := range order {
		if name == ToolOrderRest {
			ordered = append(ordered, rest...)
			continue
		}
		if def, ok := byName[name]; ok {
			ordered = append(ordered, def)
		}
	}
	return ordered, nil
}

func (r *ToolRegistry) SetToolOrder(order []string) error {
	if err := ValidateToolOrder(order); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolOrder = slices.Clone(order)
	return nil
}

func (r *ToolRegistry) ToolOrder() []string {
	return r.resolvedToolOrder()
}

func (r *ToolRegistry) Definitions() []ToolDefinition {
	return r.resolvedEntries()
}

func (r *ToolRegistry) resolvedToolOrder() []string {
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
	return parent.resolvedToolOrder()
}

func normalizeToolDefinition(def ToolDefinition) (ToolDefinition, error) {
	if def.Name == "" {
		return ToolDefinition{}, fmt.Errorf("%w: tool name is required", ErrInvalidToolRegistration)
	}
	if def.Name == ToolOrderRest {
		return ToolDefinition{}, fmt.Errorf("%w: tool name %q is reserved", ErrInvalidToolRegistration, ToolOrderRest)
	}
	if len(def.InputSchema) > 0 && !json.Valid(def.InputSchema) {
		return ToolDefinition{}, fmt.Errorf("%w: tool %q has invalid JSON input schema", ErrInvalidToolRegistration, def.Name)
	}
	if def.Pool != "" && !validToolPool(def.Pool) {
		return ToolDefinition{}, fmt.Errorf("%w: tool %q has unsupported pool %q", ErrInvalidToolRegistration, def.Name, def.Pool)
	}
	if def.Pool == "" {
		def.Pool = ToolPoolBuiltin
	}
	def.InputSchema = slices.Clone(def.InputSchema)
	return def, nil
}

func MergeToolDefinitions(layers ...[]ToolDefinition) ([]ToolDefinition, error) {
	var merged []ToolDefinition
	indexByName := make(map[string]int)
	for _, layer := range layers {
		layerSeen := make(map[string]struct{}, len(layer))
		for _, raw := range layer {
			def, err := normalizeToolDefinition(raw)
			if err != nil {
				return nil, err
			}
			if _, dup := layerSeen[def.Name]; dup {
				return nil, fmt.Errorf("%w: duplicate tool %q", ErrInvalidToolRegistration, def.Name)
			}
			layerSeen[def.Name] = struct{}{}
			if index, exists := indexByName[def.Name]; exists {
				merged[index] = def
				continue
			}
			indexByName[def.Name] = len(merged)
			merged = append(merged, def)
		}
	}
	return merged, nil
}

func (r *ToolRegistry) Register(def ToolDefinition) error {
	normalized, err := normalizeToolDefinition(def)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if index := slices.IndexFunc(r.entries, func(existing ToolDefinition) bool { return existing.Name == normalized.Name }); index >= 0 {
		r.entries[index] = normalized
		return nil
	}
	r.entries = append(r.entries, normalized)
	return nil
}

func validToolPool(pool ToolPool) bool {
	switch pool {
	case ToolPoolBuiltin, ToolPoolSandbox, ToolPoolMCP, ToolPoolControl, ToolPoolHost:
		return true
	default:
		return false
	}
}

func (r *ToolRegistry) Derive(restrictions ...ToolRestriction) *ToolRegistry {
	cloned := make([]ToolRestriction, len(restrictions))
	for i, restriction := range restrictions {
		cloned[i] = ToolRestriction{
			Allow: slices.Clone(restriction.Allow),
			Deny:  slices.Clone(restriction.Deny),
		}
	}
	return &ToolRegistry{
		parent:       r,
		restrictions: cloned,
	}
}

func (r *ToolRegistry) resolvedEntries() []ToolDefinition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	parent := r.parent
	restrictions := slices.Clone(r.restrictions)
	local := slices.Clone(r.entries)
	r.mu.RUnlock()

	var inherited []ToolDefinition
	if parent != nil {
		for _, def := range parent.resolvedEntries() {
			if restrictionsPermit(restrictions, def.Name) {
				inherited = append(inherited, def)
			}
		}
	}
	resolved := make([]ToolDefinition, 0, len(inherited)+len(local))
	indexByName := make(map[string]int, len(inherited)+len(local))
	for _, def := range inherited {
		indexByName[def.Name] = len(resolved)
		resolved = append(resolved, def)
	}
	for _, def := range local {
		if index, exists := indexByName[def.Name]; exists {
			resolved[index] = def
			continue
		}
		indexByName[def.Name] = len(resolved)
		resolved = append(resolved, def)
	}
	return resolved
}

func restrictionsPermit(restrictions []ToolRestriction, name string) bool {
	for _, restriction := range restrictions {
		if !restriction.permits(name) {
			return false
		}
	}
	return true
}

func NewToolStep(defs []ToolDefinition, order []string) (*ToolStep, error) {
	ordered, err := OrderToolDefinitions(defs, order)
	if err != nil {
		return nil, err
	}
	return buildToolStep(ordered), nil
}

func (r *ToolRegistry) Snapshot() *ToolStep {
	defs := r.resolvedEntries()
	if ordered, err := OrderToolDefinitions(defs, r.resolvedToolOrder()); err == nil {
		defs = ordered
	}
	return buildToolStep(defs)
}

func buildToolStep(defs []ToolDefinition) *ToolStep {
	byName := make(map[string]ToolDefinition, len(defs))
	schemas := make([]ToolSchema, 0, len(defs))
	for _, def := range defs {
		byName[def.Name] = def
		schemas = append(schemas, def.Schema())
	}
	return &ToolStep{
		definitions: defs,
		byName:      byName,
		schemas:     schemas,
		guidance:    buildToolGuidanceSections(defs),
	}
}

type ToolStep struct {
	definitions []ToolDefinition
	byName      map[string]ToolDefinition
	schemas     []ToolSchema
	guidance    []PromptSection
}

func (s *ToolStep) Definitions() []ToolDefinition {
	if s == nil {
		return nil
	}
	return slices.Clone(s.definitions)
}

func (s *ToolStep) Schemas() []ToolSchema {
	if s == nil {
		return nil
	}
	out := make([]ToolSchema, len(s.schemas))
	for i, schema := range s.schemas {
		out[i] = ToolSchema{
			Name:        schema.Name,
			Description: schema.Description,
			InputSchema: slices.Clone(schema.InputSchema),
		}
	}
	return out
}

func (s *ToolStep) Lookup(name string) (ToolDefinition, bool) {
	if s == nil {
		return ToolDefinition{}, false
	}
	def, ok := s.byName[name]
	return def, ok
}

func (s *ToolStep) GuidanceSections() []PromptSection {
	if s == nil {
		return nil
	}
	return slices.Clone(s.guidance)
}

type guidanceGroup struct {
	section  string
	order    int
	guidance ToolGuidance
	tools    []string
}

func buildToolGuidanceSections(defs []ToolDefinition) []PromptSection {
	groups := make(map[string]*guidanceGroup)
	for _, def := range defs {
		if def.Guidance == nil {
			continue
		}
		sectionName := def.Guidance.Section
		if sectionName == "" {
			sectionName = "tool:" + def.Name
		}
		group, exists := groups[sectionName]
		if !exists {
			group = &guidanceGroup{
				section:  sectionName,
				order:    def.Guidance.Order,
				guidance: *def.Guidance,
			}
			groups[sectionName] = group
		} else {
			group.order = def.Guidance.Order
			group.guidance = *def.Guidance
		}
		group.tools = append(group.tools, def.Name)
	}
	if len(groups) == 0 {
		return nil
	}
	ordered := make([]*guidanceGroup, 0, len(groups))
	for _, group := range groups {
		slices.Sort(group.tools)
		ordered = append(ordered, group)
	}
	slices.SortFunc(ordered, func(left, right *guidanceGroup) int {
		if diff := cmp.Compare(left.order, right.order); diff != 0 {
			return diff
		}
		return cmp.Compare(left.section, right.section)
	})
	sections := make([]PromptSection, 0, len(ordered))
	for _, group := range ordered {
		g := group.guidance
		available := slices.Clone(group.tools)
		sections = append(sections, PromptSection{
			Name:  group.section,
			Order: group.order,
			Render: func(context.Context, PromptAssembleInput) (string, error) {
				if g.Render != nil {
					return g.Render(slices.Clone(available)), nil
				}
				return g.Text, nil
			},
		})
	}
	return sections
}
