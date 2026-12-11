package skill

import (
	"cmp"
	"context"
	"regexp"
	"slices"
)

const InvocationForm = "instructions"

var skillNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func IsName(name string) bool {
	return skillNamePattern.MatchString(name)
}

type ResourceBaseKind string

const (
	ResourceBaseDirectory ResourceBaseKind = "directory"
	ResourceBaseURL       ResourceBaseKind = "url"
	ResourceBaseOpaque    ResourceBaseKind = "opaque"
)

type ResourceBase struct {
	Kind        ResourceBaseKind
	Path        string
	URL         string
	Description string
}

type InvocationPolicy struct {
	ModelInvocable bool
	UserInvocable  bool
}

func DefaultInvocationPolicy() InvocationPolicy {
	return InvocationPolicy{
		ModelInvocable: true,
		UserInvocable:  true,
	}
}

type Summary struct {
	Name         string
	Description  string
	WhenToUse    string
	Path         string
	Invocation   InvocationPolicy
	Source       string
	Provider     string
	ResourceBase *ResourceBase
}

func (s Summary) IsModelInvocable() bool {
	return s.Invocation.ModelInvocable
}

func (s Summary) IsUserInvocable() bool {
	return s.Invocation.UserInvocable
}

type Definition struct {
	Summary
	Content  string
	Metadata map[string]any
}

type CatalogSnapshot struct {
	Skills   []Summary
	Complete bool
}

type ListFunc func(ctx context.Context) (CatalogSnapshot, error)

type LoadFunc func(ctx context.Context, target Summary) (*Definition, error)

func NormalizeSummaries(skills []Summary) ([]Summary, error) {
	if len(skills) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(skills))
	normalized := make([]Summary, 0, len(skills))
	for _, s := range skills {
		if err := validateSummaryFields(s); err != nil {
			return nil, err
		}
		if _, dup := seen[s.Name]; dup {
			return nil, Errorf(ErrCodeInvalidDefinition, "duplicate skill name %q", s.Name)
		}
		seen[s.Name] = struct{}{}
		s.ResourceBase = cloneResourceBase(s.ResourceBase)
		normalized = append(normalized, s)
	}
	slices.SortFunc(normalized, func(a, b Summary) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return normalized, nil
}

func ValidateDefinition(def Definition) error {
	return validateSummaryFields(def.Summary)
}

func validateSummaryFields(s Summary) error {
	if !IsName(s.Name) {
		return Errorf(ErrCodeInvalidDefinition, "invalid skill name %q", s.Name)
	}
	if s.Description == "" {
		return Errorf(ErrCodeInvalidDefinition, "skill %q requires a description", s.Name)
	}
	return validateResourceBase(s.ResourceBase, s.Name)
}

func validateResourceBase(base *ResourceBase, skillName string) error {
	if base == nil {
		return nil
	}
	switch base.Kind {
	case ResourceBaseDirectory:
		if base.Path == "" {
			return Errorf(ErrCodeInvalidDefinition, "skill %q has empty directory resource base", skillName)
		}
	case ResourceBaseURL:
		if base.URL == "" {
			return Errorf(ErrCodeInvalidDefinition, "skill %q has empty url resource base", skillName)
		}
	case ResourceBaseOpaque:
		if base.Description == "" {
			return Errorf(ErrCodeInvalidDefinition, "skill %q has empty opaque resource base", skillName)
		}
	default:
		return Errorf(ErrCodeInvalidDefinition, "skill %q has unsupported resource base kind %q", skillName, base.Kind)
	}
	return nil
}

func cloneResourceBase(base *ResourceBase) *ResourceBase {
	if base == nil {
		return nil
	}
	copied := *base
	return &copied
}
