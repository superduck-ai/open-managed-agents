package skill

import (
	"errors"
	"strings"
	"testing"
)

func TestIsNameAndErrors(t *testing.T) {
	for _, valid := range []string{"pdf", "my-skill", "a1-b2-c3"} {
		if !IsName(valid) {
			t.Fatalf("IsName(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "Bad", "a_b", "-a", "a-", "a--b", "a/b"} {
		if IsName(invalid) {
			t.Fatalf("IsName(%q) = true, want false", invalid)
		}
	}

	cause := errors.New("io failure")
	wrapped := WrapError(ErrCodeReadFailed, "failed reading skill", cause)
	if !errors.Is(wrapped, cause) {
		t.Fatalf("WrapError does not unwrap cause")
	}
	if code, ok := ErrorCodeOf(wrapped); !ok || code != ErrCodeReadFailed {
		t.Fatalf("ErrorCodeOf = (%q, %t), want %q", code, ok, ErrCodeReadFailed)
	}
	if code, ok := ErrorCodeOf(errors.New("plain")); ok || code != "" {
		t.Fatalf("ErrorCodeOf(plain) = (%q, %t), want empty", code, ok)
	}
	var nilErr *Error
	if nilErr.Error() != "" || nilErr.Unwrap() != nil {
		t.Fatalf("nil Error methods returned non-zero")
	}
	if msg := NewError(ErrCodeNotFound, "").Error(); msg != string(ErrCodeNotFound) {
		t.Fatalf("empty message error = %q, want %q", msg, ErrCodeNotFound)
	}
	if msg := WrapError(ErrCodeNotModelInvocable, "", cause).Error(); msg != cause.Error() {
		t.Fatalf("cause fallback error = %q, want %q", msg, cause.Error())
	}
}

func TestRenderContentVariantsAndEscaping(t *testing.T) {
	dirOut := RenderContent(Definition{
		Summary: Summary{
			Name:         `a&"b<c`,
			Provider:     "oma",
			ResourceBase: &ResourceBase{Kind: ResourceBaseDirectory, Path: `/skills/a<b&c>`},
		},
		Content: "Body <raw> verbatim",
	})
	if !strings.Contains(dirOut, `<skill_content name="a&amp;&quot;b&lt;c">`) ||
		!strings.Contains(dirOut, `Base directory for this skill: /skills/a&lt;b&amp;c&gt;`) ||
		!strings.Contains(dirOut, "Body <raw> verbatim") {
		t.Fatalf("unexpected directory render:\n%s", dirOut)
	}

	urlOut := RenderContent(Definition{
		Summary: Summary{
			Name:         "web",
			Provider:     "remote",
			ResourceBase: &ResourceBase{Kind: ResourceBaseURL, URL: "https://example.com/a&b"},
		},
		Content: "URL body",
	})
	if !strings.Contains(urlOut, "Base URL for this skill: https://example.com/a&amp;b") {
		t.Fatalf("unexpected url render:\n%s", urlOut)
	}

	opaqueOut := RenderContent(Definition{
		Summary: Summary{
			Name:         "mem",
			Provider:     "memory",
			ResourceBase: &ResourceBase{Kind: ResourceBaseOpaque, Description: "bundled <assets>"},
		},
		Content: "Opaque body",
	})
	if !strings.Contains(opaqueOut, "Resources for this skill: bundled &lt;assets&gt;") {
		t.Fatalf("unexpected opaque render:\n%s", opaqueOut)
	}

	providerOut := RenderContent(Definition{
		Summary: Summary{
			Name:     "virtual",
			Provider: "host<p>",
		},
		Content: "Provider body",
	})
	if !strings.Contains(providerOut, `Resources for this skill are managed by provider "host&lt;p&gt;".`) {
		t.Fatalf("unexpected provider render:\n%s", providerOut)
	}
}

func TestNormalizeSummariesAndValidateDefinition(t *testing.T) {
	base := &ResourceBase{Kind: ResourceBaseDirectory, Path: "/skills/zebra"}
	normalized, err := NormalizeSummaries([]Summary{
		{Name: "zebra", Description: "Zebra", ResourceBase: base},
		{Name: "alpha", Description: "Alpha"},
	})
	if err != nil {
		t.Fatalf("NormalizeSummaries failed: %v", err)
	}
	if len(normalized) != 2 || normalized[0].Name != "alpha" || normalized[1].Name != "zebra" {
		t.Fatalf("unexpected normalized order: %+v", normalized)
	}
	base.Path = "/mutated"
	if normalized[1].ResourceBase == nil || normalized[1].ResourceBase.Path != "/skills/zebra" {
		t.Fatalf("ResourceBase was not cloned: %+v", normalized[1].ResourceBase)
	}

	if empty, err := NormalizeSummaries(nil); err != nil || empty != nil {
		t.Fatalf("NormalizeSummaries(nil) = (%v, %v), want (nil, nil)", empty, err)
	}

	for _, tc := range []struct {
		name string
		list []Summary
	}{
		{name: "invalid name", list: []Summary{{Name: "BadName", Description: "desc"}}},
		{name: "empty description", list: []Summary{{Name: "pdf", Description: ""}}},
		{name: "duplicate name", list: []Summary{{Name: "pdf", Description: "one"}, {Name: "pdf", Description: "two"}}},
		{name: "empty directory base", list: []Summary{{Name: "pdf", Description: "d", ResourceBase: &ResourceBase{Kind: ResourceBaseDirectory}}}},
		{name: "empty url base", list: []Summary{{Name: "pdf", Description: "d", ResourceBase: &ResourceBase{Kind: ResourceBaseURL}}}},
		{name: "empty opaque base", list: []Summary{{Name: "pdf", Description: "d", ResourceBase: &ResourceBase{Kind: ResourceBaseOpaque}}}},
		{name: "unknown resource kind", list: []Summary{{Name: "pdf", Description: "d", ResourceBase: &ResourceBase{Kind: ResourceBaseKind("other")}}}},
	} {
		_, err := NormalizeSummaries(tc.list)
		if code, ok := ErrorCodeOf(err); !ok || code != ErrCodeInvalidDefinition {
			t.Fatalf("%s: expected ErrCodeInvalidDefinition, got %v", tc.name, err)
		}
	}

	if err := ValidateDefinition(Definition{
		Summary: Summary{Name: "pdf", Description: "Read PDF", ResourceBase: &ResourceBase{Kind: ResourceBaseDirectory, Path: "/skills/pdf"}},
		Content: "Body",
	}); err != nil {
		t.Fatalf("ValidateDefinition valid failed: %v", err)
	}
	if err := ValidateDefinition(Definition{
		Summary: Summary{Name: "Bad", Description: "Read PDF"},
	}); err == nil {
		t.Fatal("expected ValidateDefinition error for invalid name")
	}
}
