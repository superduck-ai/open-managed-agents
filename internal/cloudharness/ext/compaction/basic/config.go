package basic

import (
	"errors"
	"fmt"
	"math"
)

const (
	DefaultThresholdRatio     = 0.8
	DefaultRetainRatio        = 0.16
	DefaultHeadroomTokens     = 65_536
	DefaultCompactionRetries  = 1
	DefaultMaxOverflowRetries = 1
)

var ErrInvalidConfig = errors.New("BasicCompactionConfig")

type TargetPressureConfigError struct {
	TargetKey string
	Message   string
}

func (e *TargetPressureConfigError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type ModelTarget struct {
	Provider string
	Model    string
}

func (t ModelTarget) Key() string {
	if t.Provider == "" && t.Model == "" {
		return ""
	}
	return t.Provider + "/" + t.Model
}

type PolicyConfig struct {
	ThresholdRatio        *float64
	HeadroomTokens        *int
	RetainRatio           *float64
	RetainTokens          *int
	SummarizationProvider *string
	SummarizationModel    *string
	MaxTokens             *int
	CompactionRetries     *int
	MaxOverflowRetries    *int
}

type ModelPolicyConfig struct {
	Provider string
	Model    string
	PolicyConfig
}

type Config struct {
	PolicyConfig
	ModelPolicies []ModelPolicyConfig
	Auto          *bool
}

type resolvedRetention struct {
	hasRetainTokens bool
	retainRatio     float64
	retainTokens    int
}

type ResolvedConfig struct {
	ThresholdRatio        float64
	HeadroomTokens        int
	HasRetainTokens       bool
	RetainRatio           float64
	RetainTokens          int
	SummarizationProvider string
	SummarizationModel    string
	MaxTokens             int
	CompactionRetries     int
	MaxOverflowRetries    int
	ModelPolicies         []ModelPolicyConfig
	Auto                  bool
}

type ResolvedTargetPolicy struct {
	Target                ModelTarget
	ThresholdRatio        float64
	HeadroomTokens        int
	HasRetainTokens       bool
	RetainRatio           float64
	RetainTokens          int
	SummarizationProvider string
	SummarizationModel    string
	MaxTokens             int
	CompactionRetries     int
	MaxOverflowRetries    int
}

type ResolvedCompactSpec struct {
	Target                ModelTarget
	ContextWindow         int
	ThresholdRatio        float64
	ThresholdTokens       int
	RetainTokens          int
	SummarizationProvider string
	SummarizationModel    string
	MaxTokens             int
	CompactionRetries     int
	MaxOverflowRetries    int
}

func ResolveConfig(cfg Config) (ResolvedConfig, error) {
	if err := validatePolicyConfig(cfg.PolicyConfig, "BasicCompactionConfig"); err != nil {
		return ResolvedConfig{}, err
	}
	headroomTokens := DefaultHeadroomTokens
	if cfg.HeadroomTokens != nil {
		headroomTokens = *cfg.HeadroomTokens
	}
	maxTokens := headroomTokens
	if cfg.MaxTokens != nil {
		maxTokens = *cfg.MaxTokens
	}
	if maxTokens <= 0 {
		return ResolvedConfig{}, fmt.Errorf("%w.maxTokens (explicit or from headroomTokens) (%d) must be a positive integer", ErrInvalidConfig, maxTokens)
	}
	thresholdRatio := DefaultThresholdRatio
	if cfg.ThresholdRatio != nil {
		thresholdRatio = *cfg.ThresholdRatio
	}
	retention := resolvePolicyRetention(cfg.PolicyConfig, resolvedRetention{retainRatio: DefaultRetainRatio})
	if err := validateRatioRetention(thresholdRatio, retention, "BasicCompactionConfig"); err != nil {
		return ResolvedConfig{}, err
	}
	modelPolicies, err := resolveModelPolicies(cfg.ModelPolicies, cfg.MaxTokens == nil, maxTokens, thresholdRatio, retention)
	if err != nil {
		return ResolvedConfig{}, err
	}
	auto := true
	if cfg.Auto != nil {
		auto = *cfg.Auto
	}
	summarizationProvider := ""
	if cfg.SummarizationProvider != nil {
		summarizationProvider = *cfg.SummarizationProvider
	}
	summarizationModel := ""
	if cfg.SummarizationModel != nil {
		summarizationModel = *cfg.SummarizationModel
	}
	compactionRetries := DefaultCompactionRetries
	if cfg.CompactionRetries != nil {
		compactionRetries = *cfg.CompactionRetries
	}
	maxOverflowRetries := DefaultMaxOverflowRetries
	if cfg.MaxOverflowRetries != nil {
		maxOverflowRetries = *cfg.MaxOverflowRetries
	}
	return ResolvedConfig{
		ThresholdRatio:        thresholdRatio,
		HeadroomTokens:        headroomTokens,
		HasRetainTokens:       retention.hasRetainTokens,
		RetainRatio:           retention.retainRatio,
		RetainTokens:          retention.retainTokens,
		SummarizationProvider: summarizationProvider,
		SummarizationModel:    summarizationModel,
		MaxTokens:             maxTokens,
		CompactionRetries:     compactionRetries,
		MaxOverflowRetries:    maxOverflowRetries,
		ModelPolicies:         modelPolicies,
		Auto:                  auto,
	}, nil
}

func resolveModelPolicies(
	configured []ModelPolicyConfig,
	inheritHeadroomMax bool,
	defaultMaxTokens int,
	defaultThresholdRatio float64,
	defaultRetention resolvedRetention,
) ([]ModelPolicyConfig, error) {
	if len(configured) == 0 {
		return nil, nil
	}
	seen := make(map[ModelTarget]struct{}, len(configured))
	out := make([]ModelPolicyConfig, 0, len(configured))
	for i, src := range configured {
		name := fmt.Sprintf("BasicCompactionConfig: modelPolicies[%d]", i)
		if src.Provider == "" {
			return nil, fmt.Errorf("%w: %s.provider must be a non-empty string", ErrInvalidConfig, name)
		}
		if src.Model == "" {
			return nil, fmt.Errorf("%w: %s.model must be a non-empty string", ErrInvalidConfig, name)
		}
		if err := validatePolicyConfig(src.PolicyConfig, name); err != nil {
			return nil, err
		}
		target := ModelTarget{Provider: src.Provider, Model: src.Model}
		if _, dup := seen[target]; dup {
			return nil, fmt.Errorf("%w: duplicate model policy for %s/%s", ErrInvalidConfig, src.Provider, src.Model)
		}
		seen[target] = struct{}{}
		cloned := cloneModelPolicy(src)
		if cloned.MaxTokens == nil && inheritHeadroomMax && cloned.HeadroomTokens != nil {
			v := *cloned.HeadroomTokens
			cloned.MaxTokens = &v
		}
		effectiveMax := defaultMaxTokens
		if cloned.MaxTokens != nil {
			effectiveMax = *cloned.MaxTokens
		}
		if effectiveMax <= 0 {
			return nil, fmt.Errorf("%w: %s.maxTokens (explicit or from headroomTokens) (%d) must be a positive integer", ErrInvalidConfig, name, effectiveMax)
		}
		effectiveThreshold := defaultThresholdRatio
		if cloned.ThresholdRatio != nil {
			effectiveThreshold = *cloned.ThresholdRatio
		}
		if err := validateRatioRetention(effectiveThreshold, resolvePolicyRetention(cloned.PolicyConfig, defaultRetention), name); err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	return out, nil
}

func cloneModelPolicy(src ModelPolicyConfig) ModelPolicyConfig {
	return ModelPolicyConfig{
		Provider: src.Provider,
		Model:    src.Model,
		PolicyConfig: PolicyConfig{
			ThresholdRatio:        clonePtr(src.ThresholdRatio),
			HeadroomTokens:        clonePtr(src.HeadroomTokens),
			RetainRatio:           clonePtr(src.RetainRatio),
			RetainTokens:          clonePtr(src.RetainTokens),
			SummarizationProvider: clonePtr(src.SummarizationProvider),
			SummarizationModel:    clonePtr(src.SummarizationModel),
			MaxTokens:             clonePtr(src.MaxTokens),
			CompactionRetries:     clonePtr(src.CompactionRetries),
			MaxOverflowRetries:    clonePtr(src.MaxOverflowRetries),
		},
	}
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func validatePolicyConfig(cfg PolicyConfig, name string) error {
	if cfg.ThresholdRatio != nil {
		if err := assertRatio(name+".thresholdRatio", *cfg.ThresholdRatio); err != nil {
			return err
		}
	}
	if cfg.HeadroomTokens != nil && *cfg.HeadroomTokens < 0 {
		return fmt.Errorf("%w: %s.headroomTokens (%d) must be a non-negative integer", ErrInvalidConfig, name, *cfg.HeadroomTokens)
	}
	if cfg.RetainRatio != nil {
		if err := assertRatio(name+".retainRatio", *cfg.RetainRatio); err != nil {
			return err
		}
	}
	if cfg.RetainTokens != nil && *cfg.RetainTokens < 0 {
		return fmt.Errorf("%w: %s.retainTokens (%d) must be a non-negative integer", ErrInvalidConfig, name, *cfg.RetainTokens)
	}
	if cfg.RetainRatio != nil && cfg.RetainTokens != nil {
		return fmt.Errorf("%w: %s: retainRatio and retainTokens are mutually exclusive", ErrInvalidConfig, name)
	}
	if cfg.MaxTokens != nil && *cfg.MaxTokens <= 0 {
		return fmt.Errorf("%w: %s.maxTokens (%d) must be a positive integer", ErrInvalidConfig, name, *cfg.MaxTokens)
	}
	if cfg.CompactionRetries != nil && *cfg.CompactionRetries < 0 {
		return fmt.Errorf("%w: %s.compactionRetries (%d) must be a non-negative integer", ErrInvalidConfig, name, *cfg.CompactionRetries)
	}
	if cfg.MaxOverflowRetries != nil && *cfg.MaxOverflowRetries < 0 {
		return fmt.Errorf("%w: %s.maxOverflowRetries (%d) must be a non-negative integer", ErrInvalidConfig, name, *cfg.MaxOverflowRetries)
	}
	return validateSummarizationPair(cfg, name)
}

func validateSummarizationPair(cfg PolicyConfig, name string) error {
	if cfg.SummarizationProvider == nil && cfg.SummarizationModel == nil {
		return nil
	}
	if cfg.SummarizationProvider == nil || cfg.SummarizationModel == nil ||
		(*cfg.SummarizationProvider == "") != (*cfg.SummarizationModel == "") {
		return fmt.Errorf("%w: %s: summarizationProvider and summarizationModel must be set together as an empty or non-empty pair", ErrInvalidConfig, name)
	}
	return nil
}

func assertRatio(name string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value > 1 {
		return fmt.Errorf("%w: %s (%v) must be a number in (0, 1]", ErrInvalidConfig, name, value)
	}
	return nil
}

func resolvePolicyRetention(cfg PolicyConfig, fallback resolvedRetention) resolvedRetention {
	if cfg.RetainTokens != nil {
		return resolvedRetention{hasRetainTokens: true, retainTokens: *cfg.RetainTokens}
	}
	if cfg.RetainRatio != nil {
		return resolvedRetention{retainRatio: *cfg.RetainRatio}
	}
	return fallback
}

func validateRatioRetention(thresholdRatio float64, retention resolvedRetention, name string) error {
	if !retention.hasRetainTokens && retention.retainRatio >= thresholdRatio {
		return fmt.Errorf(
			"%w: %s: retainRatio (%v) must be less than the resolved thresholdRatio (%v)",
			ErrInvalidConfig, name, retention.retainRatio, thresholdRatio,
		)
	}
	return nil
}

func ResolveTargetPolicy(cfg ResolvedConfig, target ModelTarget) ResolvedTargetPolicy {
	var override *ModelPolicyConfig
	for i := range cfg.ModelPolicies {
		if cfg.ModelPolicies[i].Provider == target.Provider && cfg.ModelPolicies[i].Model == target.Model {
			override = &cfg.ModelPolicies[i]
			break
		}
	}
	inherited := resolvedRetention{
		hasRetainTokens: cfg.HasRetainTokens,
		retainRatio:     cfg.RetainRatio,
		retainTokens:    cfg.RetainTokens,
	}
	resolved := ResolvedTargetPolicy{
		Target:                target,
		ThresholdRatio:        cfg.ThresholdRatio,
		HeadroomTokens:        cfg.HeadroomTokens,
		HasRetainTokens:       inherited.hasRetainTokens,
		RetainRatio:           inherited.retainRatio,
		RetainTokens:          inherited.retainTokens,
		SummarizationProvider: cfg.SummarizationProvider,
		SummarizationModel:    cfg.SummarizationModel,
		MaxTokens:             cfg.MaxTokens,
		CompactionRetries:     cfg.CompactionRetries,
		MaxOverflowRetries:    cfg.MaxOverflowRetries,
	}
	if override == nil {
		return resolved
	}
	if override.ThresholdRatio != nil {
		resolved.ThresholdRatio = *override.ThresholdRatio
	}
	if override.HeadroomTokens != nil {
		resolved.HeadroomTokens = *override.HeadroomTokens
	}
	ret := resolvePolicyRetention(override.PolicyConfig, inherited)
	resolved.HasRetainTokens = ret.hasRetainTokens
	resolved.RetainRatio = ret.retainRatio
	resolved.RetainTokens = ret.retainTokens
	if override.SummarizationProvider != nil {
		resolved.SummarizationProvider = *override.SummarizationProvider
	}
	if override.SummarizationModel != nil {
		resolved.SummarizationModel = *override.SummarizationModel
	}
	if override.MaxTokens != nil {
		resolved.MaxTokens = *override.MaxTokens
	}
	if override.CompactionRetries != nil {
		resolved.CompactionRetries = *override.CompactionRetries
	}
	if override.MaxOverflowRetries != nil {
		resolved.MaxOverflowRetries = *override.MaxOverflowRetries
	}
	return resolved
}

func ResolveCompactSpec(policy ResolvedTargetPolicy, contextWindow int, reservedCompletionTokens int) (ResolvedCompactSpec, error) {
	targetKey := policy.Target.Key()
	if contextWindow <= 0 {
		return ResolvedCompactSpec{}, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message:   fmt.Sprintf("BasicCompactionConfig: contextWindow (%d) must be a positive integer", contextWindow),
		}
	}
	if reservedCompletionTokens < 0 {
		return ResolvedCompactSpec{}, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message:   fmt.Sprintf("BasicCompactionConfig: reservedCompletionTokens (%d) must be a non-negative integer", reservedCompletionTokens),
		}
	}
	messageBudgetTokens := contextWindow - reservedCompletionTokens
	if messageBudgetTokens <= 0 {
		return ResolvedCompactSpec{}, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message: fmt.Sprintf(
				"compaction-basic: %s reserves %d completion tokens of its %d-token context window, leaving no message budget",
				targetKey, reservedCompletionTokens, contextWindow,
			),
		}
	}
	pressureBudgetTokens := messageBudgetTokens - policy.HeadroomTokens
	if pressureBudgetTokens <= 0 {
		return ResolvedCompactSpec{}, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message: fmt.Sprintf(
				"compaction-basic: %s reserves %d completion tokens and %d headroom tokens of its %d-token context window, leaving no pressure budget",
				targetKey, reservedCompletionTokens, policy.HeadroomTokens, contextWindow,
			),
		}
	}
	thresholdTokens := int(math.Floor(math.Min(
		float64(contextWindow)*policy.ThresholdRatio,
		float64(pressureBudgetTokens),
	)))
	retainTokens := policy.RetainTokens
	if !policy.HasRetainTokens {
		retainTokens = int(math.Floor(float64(messageBudgetTokens) * policy.RetainRatio))
	}
	if retainTokens >= thresholdTokens {
		return ResolvedCompactSpec{}, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message: fmt.Sprintf(
				"BasicCompactionConfig: %s retainTokens (%d) must be less than threshold tokens %d",
				targetKey, retainTokens, thresholdTokens,
			),
		}
	}
	return ResolvedCompactSpec{
		Target:                policy.Target,
		ContextWindow:         contextWindow,
		ThresholdRatio:        policy.ThresholdRatio,
		ThresholdTokens:       thresholdTokens,
		RetainTokens:          retainTokens,
		SummarizationProvider: policy.SummarizationProvider,
		SummarizationModel:    policy.SummarizationModel,
		MaxTokens:             policy.MaxTokens,
		CompactionRetries:     policy.CompactionRetries,
		MaxOverflowRetries:    policy.MaxOverflowRetries,
	}, nil
}
