package toolskill

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
)

type Scope struct {
	Disabled            bool
	List                skill.ListFunc
	Load                skill.LoadFunc
	AllowUserInvocation *bool
	PublishedCatalog    bool
	HasPriorCompaction  bool
	InjectionBaseID     string
}

type Config struct {
	ExtensionName               string
	ToolName                    string
	List                        skill.ListFunc
	Load                        skill.LoadFunc
	CatalogDescriptionMaxLength int
	ExcludedSkills              []string
	PreStepPriority             int
	DisableToolRegistration     bool
	ResolveScope                func(ctx context.Context, req harness.PreStepRequest) (Scope, error)
	ResolveToolCallbacks        func(ctx context.Context, exec harness.ToolExecution) (skill.ListFunc, skill.LoadFunc, error)
	OnDiscoveryError            func(ctx context.Context, err error)
}

type resolvedConfig struct {
	extensionName               string
	toolName                    string
	list                        skill.ListFunc
	load                        skill.LoadFunc
	catalogDescriptionMaxLength int
	excluded                    map[string]struct{}
	excludedList                []string
	preStepPriority             int
	disableToolRegistration     bool
	resolveScope                func(ctx context.Context, req harness.PreStepRequest) (Scope, error)
	resolveToolCallbacks        func(ctx context.Context, exec harness.ToolExecution) (skill.ListFunc, skill.LoadFunc, error)
	onDiscoveryError            func(ctx context.Context, err error)
}

func resolveConfig(cfg Config) (resolvedConfig, error) {
	extName := cfg.ExtensionName
	if extName == "" {
		extName = ExtensionName
	}
	toolName := cfg.ToolName
	if toolName == "" {
		toolName = DefaultToolName
	}
	maxLen := cfg.CatalogDescriptionMaxLength
	if maxLen == 0 {
		maxLen = DefaultCatalogDescriptionMaxLength
	}
	if maxLen < MinCatalogDescriptionMaxLength {
		return resolvedConfig{}, skill.Errorf(skill.ErrCodeInvalidDefinition, "tool-skill: catalogDescriptionMaxLength must be an integer greater than or equal to %d", MinCatalogDescriptionMaxLength)
	}
	excluded := make(map[string]struct{}, len(cfg.ExcludedSkills))
	var excludedList []string
	for _, name := range cfg.ExcludedSkills {
		if !skill.IsName(name) {
			return resolvedConfig{}, skill.Errorf(skill.ErrCodeInvalidDefinition, "invalid excluded skill name %q", name)
		}
		if _, dup := excluded[name]; !dup {
			excluded[name] = struct{}{}
			excludedList = append(excludedList, name)
		}
	}
	priority := cfg.PreStepPriority
	if priority == 0 {
		priority = DefaultPreStepPriority
	}
	return resolvedConfig{
		extensionName:               extName,
		toolName:                    toolName,
		list:                        cfg.List,
		load:                        cfg.Load,
		catalogDescriptionMaxLength: maxLen,
		excluded:                    excluded,
		excludedList:                excludedList,
		preStepPriority:             priority,
		disableToolRegistration:     cfg.DisableToolRegistration,
		resolveScope:                cfg.ResolveScope,
		resolveToolCallbacks:        cfg.ResolveToolCallbacks,
		onDiscoveryError:            cfg.OnDiscoveryError,
	}, nil
}

func ToolInputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","description":"The exact skill name from the available skills list."}}}`)
}

func BuildToolDefinition(cfg Config) (harness.ToolDefinition, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return harness.ToolDefinition{}, err
	}
	return harness.ToolDefinition{
		Name:        rc.toolName,
		Description: "Load the full instructions for a skill. Call it before acting on a task that names or clearly matches a skill in the session skill catalog.",
		InputSchema: ToolInputSchema(),
		Pool:        harness.ToolPoolControl,
		IsConcurrencySafe: func(string) bool {
			return true
		},
		Execute: func(ctx context.Context, exec harness.ToolExecution) (harness.ToolResult, error) {
			listFn := rc.list
			loadFn := rc.load
			if rc.resolveToolCallbacks != nil {
				resolvedList, resolvedLoad, resolveErr := rc.resolveToolCallbacks(ctx, exec)
				if resolveErr != nil {
					return harness.ToolResult{}, resolveErr
				}
				if resolvedList != nil {
					listFn = resolvedList
				}
				if resolvedLoad != nil {
					loadFn = resolvedLoad
				}
			}
			return Execute(ctx, listFn, loadFn, rc.excludedList, exec.Call.ID, json.RawMessage(exec.Call.Arguments)), nil
		},
	}, nil
}

func Execute(
	ctx context.Context,
	list skill.ListFunc,
	load skill.LoadFunc,
	excluded []string,
	callID harness.ToolCallID,
	rawArgs json.RawMessage,
) harness.ToolResult {
	fail := func(text string) harness.ToolResult {
		return harness.ToolResult{CallID: callID, Text: text, Failed: true}
	}
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return fail("Invalid skill arguments.")
	}
	if !skill.IsName(args.Name) {
		return fail(fmt.Sprintf("invalid skill name %q", args.Name))
	}
	if list == nil || load == nil || slices.Contains(excluded, args.Name) {
		return fail(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	snapshot, err := list(ctx)
	if err != nil {
		return fail(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	summaries, err := skill.NormalizeSummaries(snapshot.Skills)
	if err != nil {
		return fail(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	var summary *skill.Summary
	for i := range summaries {
		if summaries[i].Name == args.Name {
			summary = &summaries[i]
			break
		}
	}
	if summary == nil {
		if !snapshot.Complete {
			return fail(fmt.Sprintf("skill %q could not be loaded", args.Name))
		}
		return fail(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	if !summary.IsModelInvocable() {
		return fail(fmt.Sprintf("skill %q is not available for model invocation", args.Name))
	}
	loaded, err := load(ctx, *summary)
	if err != nil {
		return fail(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	if loaded == nil {
		return fail(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	if skill.ValidateDefinition(*loaded) != nil {
		return fail(fmt.Sprintf("skill %q could not be loaded", args.Name))
	}
	if loaded.Name != summary.Name {
		return fail(fmt.Sprintf("skill %q is unknown or no longer available", args.Name))
	}
	if !loaded.IsModelInvocable() {
		return fail(fmt.Sprintf("skill %q is not available for model invocation", args.Name))
	}
	return harness.ToolResult{
		CallID: callID,
		Text:   skill.RenderContent(*loaded),
	}
}

type stepSkillMemoKey struct{}

type stepSkillMemo struct {
	resolved bool
	disabled bool
	scope    Scope
	snapshot *skill.CatalogSnapshot
}

type extension struct {
	rc resolvedConfig
}

func New(cfg Config) (harness.Extension, error) {
	rc, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	if rc.list == nil && rc.resolveScope == nil {
		return nil, skill.NewError(skill.ErrCodeInvalidDefinition, "tool-skill requires List or ResolveScope")
	}
	return extension{rc: rc}, nil
}

func (e extension) Name() string {
	return e.rc.extensionName
}

func (e extension) Register(b *harness.ExtensionBuilder) error {
	if !e.rc.disableToolRegistration {
		def, err := BuildToolDefinition(Config{
			ExtensionName:               e.rc.extensionName,
			ToolName:                    e.rc.toolName,
			List:                        e.rc.list,
			Load:                        e.rc.load,
			CatalogDescriptionMaxLength: e.rc.catalogDescriptionMaxLength,
			ExcludedSkills:              e.rc.excludedList,
			ResolveToolCallbacks:        e.rc.resolveToolCallbacks,
		})
		if err != nil {
			return err
		}
		b.Tool(def)
	}
	b.UsePreStep(e.rc.extensionName+":invocation", e.rc.preStepPriority, e.invocationPreStep)
	b.UsePreStep(e.rc.extensionName+":catalog", e.rc.preStepPriority+1, e.catalogPreStep)
	return nil
}

func (e extension) resolveStepScope(ctx context.Context, req harness.PreStepRequest, memo *stepSkillMemo) (Scope, bool, error) {
	if memo != nil && memo.resolved {
		return memo.scope, memo.disabled, nil
	}
	scope := Scope{List: e.rc.list, Load: e.rc.load}
	if e.rc.resolveScope != nil {
		resolved, err := e.rc.resolveScope(ctx, req)
		if err != nil {
			return Scope{}, false, err
		}
		scope = resolved
		if !scope.Disabled {
			if scope.List == nil {
				scope.List = e.rc.list
			}
			if scope.Load == nil {
				scope.Load = e.rc.load
			}
		}
	}
	disabled := scope.Disabled || scope.List == nil
	if memo != nil {
		memo.resolved = true
		memo.disabled = disabled
		memo.scope = scope
	}
	return scope, disabled, nil
}

func (e extension) loadNormalizedSnapshot(ctx context.Context, list skill.ListFunc) (skill.CatalogSnapshot, error) {
	snapshot, err := list(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return skill.CatalogSnapshot{}, ctx.Err()
		}
		if e.rc.onDiscoveryError != nil {
			e.rc.onDiscoveryError(ctx, err)
		}
		return skill.CatalogSnapshot{Complete: false}, nil
	}
	normalized, err := skill.NormalizeSummaries(snapshot.Skills)
	if err != nil {
		if e.rc.onDiscoveryError != nil {
			e.rc.onDiscoveryError(ctx, err)
		}
		return skill.CatalogSnapshot{Complete: false}, nil
	}
	snapshot.Skills = normalized
	return snapshot, nil
}

func (e extension) catalogPreStep(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	decision, err := next(ctx, req)
	if err != nil || decision.Reject || ctx.Err() != nil {
		return decision, err
	}
	memo, _ := ctx.Value(stepSkillMemoKey{}).(*stepSkillMemo)
	scope, disabled, err := e.resolveStepScope(ctx, req, memo)
	if err != nil {
		return harness.PreStepDecision{}, err
	}
	if disabled {
		return decision, nil
	}
	snapshot, err := e.loadNormalizedSnapshot(ctx, scope.List)
	if err != nil {
		return harness.PreStepDecision{}, err
	}
	if memo != nil {
		copied := snapshot
		memo.snapshot = &copied
	}
	entries := CatalogEntries(snapshot.Skills, e.rc.excluded, e.rc.catalogDescriptionMaxLength)
	incomplete := !snapshot.Complete
	digest := DigestCatalog(entries, incomplete)
	visibleDigest, visibleFound := visibleCatalogDigest(decision.History)
	existingIdx, existingDigest := findInjectedCatalog(decision.InjectedMessages)

	if visibleFound && visibleDigest == digest {
		if existingIdx >= 0 {
			decision.InjectedMessages = removeInjectedAt(decision.InjectedMessages, existingIdx)
		}
		return decision, nil
	}
	if existingIdx >= 0 && existingDigest == digest {
		return decision, nil
	}
	if !visibleFound && !scope.PublishedCatalog && len(entries) == 0 && !incomplete {
		if existingIdx >= 0 {
			decision.InjectedMessages = removeInjectedAt(decision.InjectedMessages, existingIdx)
		}
		return decision, nil
	}

	update := visibleFound || scope.PublishedCatalog || scope.HasPriorCompaction || hasCompactionCheckpoint(decision.History)
	id := scope.InjectionBaseID
	if id == "" {
		id = defaultInjectionBaseID(req.Inputs)
	}
	catalogMsg := harness.InjectedMessage{
		ID:      id + ":skill-catalog:" + digest[:12],
		Message: RenderCatalogMessage(entries, incomplete, update),
	}
	injected := slices.Clone(decision.InjectedMessages)
	if existingIdx >= 0 {
		injected[existingIdx] = catalogMsg
	} else {
		injected = append(injected, catalogMsg)
	}
	decision.InjectedMessages = injected
	return decision, nil
}

func (e extension) invocationPreStep(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	memo := &stepSkillMemo{}
	decision, err := next(context.WithValue(ctx, stepSkillMemoKey{}, memo), req)
	if err != nil || decision.Reject || ctx.Err() != nil {
		return decision, err
	}
	scope, disabled, err := e.resolveStepScope(ctx, req, memo)
	if err != nil {
		return harness.PreStepDecision{}, err
	}
	if disabled || scope.Load == nil {
		return decision, nil
	}
	if scope.AllowUserInvocation != nil && !*scope.AllowUserInvocation {
		return decision, nil
	}
	inputs := decision.Inputs
	if len(inputs) == 0 {
		inputs = req.Inputs
	}
	var names []string
	for _, name := range ExtractUserMessageGestures(inputs) {
		if _, skip := e.rc.excluded[name]; !skip {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return decision, nil
	}
	var snapshot skill.CatalogSnapshot
	if memo.snapshot != nil {
		snapshot = *memo.snapshot
	} else {
		snapshot, err = e.loadNormalizedSnapshot(ctx, scope.List)
		if err != nil {
			return harness.PreStepDecision{}, err
		}
	}
	if !snapshot.Complete && len(snapshot.Skills) == 0 {
		return decision, nil
	}
	byName := make(map[string]skill.Summary, len(snapshot.Skills))
	for _, s := range snapshot.Skills {
		byName[s.Name] = s
	}
	baseID := scope.InjectionBaseID
	if baseID == "" {
		baseID = defaultInjectionBaseID(inputs)
	}
	var additions []harness.InjectedMessage
	for _, name := range names {
		summary, ok := byName[name]
		if !ok || !summary.IsUserInvocable() {
			continue
		}
		def, loadErr := scope.Load(ctx, summary)
		if loadErr != nil {
			if ctx.Err() != nil {
				return harness.PreStepDecision{}, ctx.Err()
			}
			if e.rc.onDiscoveryError != nil {
				e.rc.onDiscoveryError(ctx, loadErr)
			}
			continue
		}
		if def == nil || skill.ValidateDefinition(*def) != nil || def.Name != summary.Name || !def.IsUserInvocable() {
			continue
		}
		additions = append(additions, harness.InjectedMessage{
			ID:      baseID + ":skill-invocation:" + name,
			Message: RenderInvocationMessage(*def),
		})
	}
	if len(additions) == 0 {
		return decision, nil
	}
	decision.InjectedMessages = append(slices.Clone(decision.InjectedMessages), additions...)
	return decision, nil
}

func visibleCatalogDigest(history []harness.Message) (string, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(harness.UserMessage)
		if !ok || user.Source == nil || user.Source.Kind != harness.MessageSourceSkillCatalog {
			continue
		}
		return DigestCatalog(user.Source.Entries, user.Source.Incomplete), true
	}
	return "", false
}

func findInjectedCatalog(injected []harness.InjectedMessage) (int, string) {
	for i, item := range injected {
		if item.Message.Source != nil && item.Message.Source.Kind == harness.MessageSourceSkillCatalog {
			return i, DigestCatalog(item.Message.Source.Entries, item.Message.Source.Incomplete)
		}
	}
	return -1, ""
}

func hasCompactionCheckpoint(history []harness.Message) bool {
	for _, msg := range history {
		user, ok := msg.(harness.UserMessage)
		if ok && user.Source != nil && user.Source.Kind == harness.MessageSourceCompactionCheckpoint {
			return true
		}
	}
	return false
}

func removeInjectedAt(injected []harness.InjectedMessage, idx int) []harness.InjectedMessage {
	out := make([]harness.InjectedMessage, 0, len(injected)-1)
	out = append(out, injected[:idx]...)
	out = append(out, injected[idx+1:]...)
	return out
}

func defaultInjectionBaseID(inputs []harness.StepInput) string {
	if len(inputs) > 0 && inputs[0].DedupID != "" {
		return inputs[0].DedupID
	}
	return "skill"
}
