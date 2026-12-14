package codesessions

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
)

func TestHarnessWebToolsVisibilityAndPool(t *testing.T) {
	defaultSession := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401"}]}`)}
	tools, err := HarnessModelTools(defaultSession)
	if err != nil {
		t.Fatalf("HarnessModelTools(default) error: %v", err)
	}
	hasSearch := slices.ContainsFunc(tools, func(d sandboxtools.Definition) bool { return d.Name == "web_search" })
	hasFetch := slices.ContainsFunc(tools, func(d sandboxtools.Definition) bool { return d.Name == "web_fetch" })
	if !hasSearch || !hasFetch {
		t.Fatalf("expected default toolset to include web_search and web_fetch, got %+v", tools)
	}

	selective := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"web_fetch","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)}
	selTools, err := HarnessModelTools(selective)
	if err != nil || len(selTools) != 1 || selTools[0].Name != "web_fetch" {
		t.Fatalf("selective web tools = (%+v, %v)", selTools, err)
	}
	for _, tool := range selTools {
		if !json.Valid(tool.InputSchema) {
			t.Fatalf("invalid schema for %s", tool.Name)
		}
	}

	subClaim := db.HarnessTurnClaim{
		Subagent: &db.SessionThread{
			AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"web_search","enabled":true}]}]}`),
		},
	}
	subDefs, err := HarnessExecutionToolDefinitions(defaultSession, subClaim)
	if err != nil || len(subDefs) != 1 || subDefs[0].Name != "web_search" || subDefs[0].Pool != harness.ToolPoolHost {
		t.Fatalf("subagent web defs = (%+v, %v)", subDefs, err)
	}

	if got := harnessCompletionPool("web_search"); got != harness.ToolPoolHost {
		t.Fatalf("harnessCompletionPool(web_search) = %q, want %q", got, harness.ToolPoolHost)
	}
	if got := harnessCompletionPool("web_fetch"); got != harness.ToolPoolHost {
		t.Fatalf("harnessCompletionPool(web_fetch) = %q, want %q", got, harness.ToolPoolHost)
	}
	if !sessioncontract.HarnessToolConcurrencySafe("web_search") || !sessioncontract.HarnessToolConcurrencySafe("web_fetch") {
		t.Fatal("expected web_search and web_fetch to be concurrency safe")
	}
}

func TestHarnessWebToolsValidationAndApproval(t *testing.T) {
	calls := []ModelRequestToolUse{
		{ID: "call_search", Name: "web_search", Input: json.RawMessage(`{"query":"example"}`)},
		{ID: "call_fetch", Name: "web_fetch", Input: json.RawMessage(`{"url":"https://example.com"}`)},
	}
	if !validHarnessTools(ModelRequestResult{
		ToolUses:   calls,
		ToolUseIDs: []string{"call_search", "call_fetch"},
	}) {
		t.Fatal("expected web_search and web_fetch calls to pass validHarnessTools")
	}
	req := &ModelRequest{harnessLease: &db.HarnessTurnLease{}}
	for _, call := range calls {
		if !harnessToolAsks(req, call, resolvedToolPermissionAsk) {
			t.Fatalf("expected harnessToolAsks(%s, ask) = true", call.Name)
		}
		if harnessToolAsks(req, call, resolvedToolPermissionAllow) {
			t.Fatalf("expected harnessToolAsks(%s, allow) = false", call.Name)
		}
	}
}

func TestHarnessWebToolDenyAndErrorMapping(t *testing.T) {
	h := &Handler{}
	res, err := h.harnessWebToolOutcome(context.Background(), db.CodeSession{}, db.SandboxToolCallScope{}, db.HarnessTool{
		Name:        "web_fetch",
		Decision:    "deny",
		DenyMessage: "blocked by user",
	})
	if err != nil || !res.Failed || !strings.Contains(res.Text, "blocked by user") {
		t.Fatalf("deny outcome = (%+v, %v)", res, err)
	}

	badArgs, err := h.executeHarnessWebFetch(context.Background(), db.CodeSession{}, db.HarnessTool{
		Name:      "web_fetch",
		Arguments: json.RawMessage(`{"url":"https://example.com","unknown":true}`),
	}, webtools.Policy{})
	if err != nil || !badArgs.Failed || !strings.Contains(badArgs.Text, "Invalid web_fetch arguments") {
		t.Fatalf("badArgs outcome = (%+v, %v)", badArgs, err)
	}

	unconfigured, err := h.executeHarnessWebSearch(context.Background(), db.CodeSession{}, db.HarnessTool{
		Name:      "web_search",
		Arguments: json.RawMessage(`{"query":"example"}`),
	}, webtools.Policy{})
	if err != nil || !unconfigured.Failed || !strings.Contains(strings.ToLower(unconfigured.Text), "not configured") {
		t.Fatalf("unconfigured search outcome = (%+v, %v)", unconfigured, err)
	}

	mapped := harnessWebToolErrorResult(apperr.New(apperr.PermissionDenied, "url_not_allowed", nil))
	if !mapped.Failed || mapped.Text != "url_not_allowed" {
		t.Fatalf("mapped error = %+v", mapped)
	}
}
