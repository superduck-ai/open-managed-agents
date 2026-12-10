package systemprompt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

var ErrInvalidTemplate = errors.New("invalid prompt template")

type VariableProvider func(ctx context.Context, input harness.PromptAssembleInput) (string, bool, error)

func ValidVariableName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if i == 0 {
			if ch < 'a' || ch > 'z' {
				return false
			}
			continue
		}
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}

func Interpolate(text string, variables map[string]string, owner string) (string, error) {
	var out strings.Builder
	last := 0
	for {
		rel := strings.Index(text[last:], "{{")
		if rel < 0 {
			out.WriteString(text[last:])
			return out.String(), nil
		}
		open := last + rel
		closeRel := strings.Index(text[open+2:], "}}")
		if closeRel < 0 {
			out.WriteString(text[last:])
			return out.String(), nil
		}
		closeIdx := open + 2 + closeRel
		rawName := text[open+2 : closeIdx]
		if strings.ContainsAny(rawName, "{}") {
			return "", fmt.Errorf("%w: malformed variable reference in %q", ErrInvalidTemplate, owner)
		}
		if !ValidVariableName(rawName) {
			return "", fmt.Errorf("%w: invalid variable name %q in %q", ErrInvalidTemplate, rawName, owner)
		}
		value, ok := variables[rawName]
		if !ok {
			known := make([]string, 0, len(variables))
			for key := range variables {
				known = append(known, key)
			}
			slices.Sort(known)
			return "", fmt.Errorf("%w: unknown variable %q in %q (known: %s)", ErrInvalidTemplate, rawName, owner, strings.Join(known, ", "))
		}
		out.WriteString(text[last:open])
		out.WriteString(value)
		last = closeIdx + 2
	}
}

func RenderTemplate(text string, interpolate bool, variables map[string]string, owner string) (string, error) {
	if !interpolate {
		return text, nil
	}
	return Interpolate(text, variables, owner)
}

func resolveVariables(ctx context.Context, input harness.PromptAssembleInput, providers map[string]VariableProvider) (map[string]string, error) {
	if len(providers) == 0 {
		return nil, nil
	}
	resolved := make(map[string]string, len(providers))
	for name, provider := range providers {
		if !ValidVariableName(name) {
			return nil, fmt.Errorf("%w: invalid variable name %q", ErrInvalidTemplate, name)
		}
		if provider == nil {
			continue
		}
		val, ok, err := provider(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("resolve prompt variable %q: %w", name, err)
		}
		if ok {
			resolved[name] = val
		}
	}
	return resolved, nil
}
