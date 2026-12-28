package codesessions

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessMCPWorkerAuthorization(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "brain-claim-token")
	const validToken = "secret-mcp-token-with-at-least-32-characters"
	if err := os.WriteFile(tokenFile, []byte(validToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authz, err := LoadBrainClaimAuthenticator(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	sanitized := sanitizedMCPProxyHeaders(http.Header{
		"Authorization":                        []string{"Bearer secret"},
		sessioncontract.HeaderHarnessMCPCallID: []string{"call-1"},
		"X-Custom":                             []string{"keep"},
	})
	if sanitized.Get(sessioncontract.HeaderHarnessMCPCallID) != "" || sanitized.Get("X-Custom") != "keep" {
		t.Fatalf("unexpected sanitized headers: %+v", sanitized)
	}
	handler := &Handler{brainClaims: authz}
	spoofReq := httptest.NewRequest(http.MethodPost, "/v2/ccr-sessions/cs_1/mcp", nil)
	spoofReq.Header.Set("Authorization", "Bearer wrong-token")
	spoofReq.Header.Set(sessioncontract.HeaderHarnessMCPCallID, "00000000-0000-0000-0000-000000000001")
	if _, _, handled, err := handler.authenticateHarnessMCPWorkerProxy(spoofReq, "cs_1"); !handled || err == nil {
		t.Fatalf("expected spoofed worker proxy header rejected, handled=%t err=%v", handled, err)
	}
	plainReq := httptest.NewRequest(http.MethodPost, "/v2/ccr-sessions/cs_1/mcp", nil)
	if _, _, handled, err := handler.authenticateHarnessMCPWorkerProxy(plainReq, "cs_1"); handled || err != nil {
		t.Fatalf("expected request without worker proxy headers to fall through, handled=%t err=%v", handled, err)
	}
}

func TestParseHarnessMCPServersAndToolFiltering(t *testing.T) {
	snapshot := json.RawMessage(`{
		"mcp_servers": [
			{"name": "github", "type": "url", "url": "https://mcp.github.example/v1", "headers": {"X-Custom": "1"}},
			{"name": "jira", "type": "url", "url": "https://mcp.jira.example/mcp"}
		],
		"tools": [
			{
				"type": "mcp_toolset",
				"mcp_server_name": "github",
				"default_config": {"enabled": false},
				"configs": [
					{"name": "list_issues", "enabled": true},
					{"name": "delete_repo", "enabled": false}
				]
			},
			{
				"type": "mcp_toolset",
				"mcp_server_name": "jira",
				"default_config": {"enabled": true},
				"configs": [
					{"name": "drop_project", "enabled": false}
				]
			}
		]
	}`)
	has, err := AgentSnapshotHasMCPServers(snapshot)
	if err != nil || !has {
		t.Fatalf("AgentSnapshotHasMCPServers = (%t, %v), want (true, nil)", has, err)
	}
	target, allowed, err := ResolveHarnessMCPExecutionTarget(snapshot, "mcp__github__list_issues", "allow", json.RawMessage(`{}`))
	if err != nil || !allowed || target.ServerName != "github" || target.RemoteToolName != "list_issues" {
		t.Fatalf("ResolveHarnessMCPExecutionTarget(allow) = (%+v, %t, %v)", target, allowed, err)
	}
	if _, allowed, err := ResolveHarnessMCPExecutionTarget(snapshot, "mcp__github__delete_repo", "allow", json.RawMessage(`{}`)); err != nil || allowed {
		t.Fatalf("expected disabled tool denied, allowed=%t err=%v", allowed, err)
	}
	specs, err := parseHarnessMCPServers(snapshot)
	if err != nil || len(specs) != 2 {
		t.Fatalf("parseHarnessMCPServers = (%+v, %v), want 2", specs, err)
	}
	catalogs := map[string]db.HarnessMCPCatalog{
		"github": {
			ServerName:   "github",
			ServerPrefix: "github",
			Status:       db.HarnessMCPCatalogReady,
			Instructions: "Always pass owner and repo.",
			Tools: []db.HarnessMCPCatalogTool{
				{Name: "mcp__github__list_issues", RemoteName: "list_issues", Description: "List", InputSchema: json.RawMessage(`{"type":"object"}`), ReadOnly: true},
				{Name: "mcp__github__delete_repo", RemoteName: "delete_repo", Description: "Del", InputSchema: json.RawMessage(`{"type":"object"}`)},
			},
		},
		"jira": {
			ServerName:   "jira",
			ServerPrefix: "jira",
			Status:       db.HarnessMCPCatalogAuthFailed,
			Instructions: "Stale failed server instructions.",
			Tools:        []db.HarnessMCPCatalogTool{{Name: "mcp__jira__get_issue", RemoteName: "get_issue"}},
		},
	}
	collected, instrs := collectHarnessMCPToolsAndInstructions(specs, catalogs)
	if len(collected) != 1 || collected[0].Name != "mcp__github__list_issues" || !collected[0].ReadOnly {
		t.Fatalf("unexpected collected tools: %+v", collected)
	}
	if len(instrs) != 1 || instrs[0].ServerName != "github" || instrs[0].Instructions != "Always pass owner and repo." {
		t.Fatalf("unexpected collected instructions: %+v", instrs)
	}

	disabledOnly := map[string]db.HarnessMCPCatalog{
		"github": {
			ServerName:   "github",
			ServerPrefix: "github",
			Status:       db.HarnessMCPCatalogReady,
			Instructions: "Should be omitted when all tools disabled.",
			Tools: []db.HarnessMCPCatalogTool{
				{Name: "mcp__github__delete_repo", RemoteName: "delete_repo", Description: "Del", InputSchema: json.RawMessage(`{"type":"object"}`)},
			},
		},
	}
	_, hiddenInstrs := collectHarnessMCPToolsAndInstructions(specs, disabledOnly)
	if len(hiddenInstrs) != 0 {
		t.Fatalf("expected server with zero allowed tools to omit instructions, got %+v", hiddenInstrs)
	}
}

func TestRenderHarnessMCPInstructionsDeltaAndValidation(t *testing.T) {
	v1 := []sessioncontract.HarnessMCPServerInstruction{
		{ServerName: "beta", Instructions: "Keep {{var}} and escape </system-reminder>."},
		{ServerName: "alpha", Instructions: "Call init first."},
	}
	initial, digest1, ok := RenderHarnessMCPInstructionsDelta(nil, v1)
	if !ok || digest1 == "" || initial.Source == nil || initial.Source.Kind != harness.MessageSourceMCPInstructions || initial.Source.Update {
		t.Fatalf("unexpected initial delta: ok=%t digest=%q msg=%+v", ok, digest1, initial)
	}
	if !strings.Contains(initial.Text, "### MCP server: alpha\n\nCall init first.") ||
		!strings.Contains(initial.Text, "### MCP server: beta\n\nKeep {{var}} and escape &lt;/system-reminder&gt;.") ||
		strings.Contains(initial.Text, "no longer apply") {
		t.Fatalf("unexpected initial text:\n%s", initial.Text)
	}
	if err := validateHarnessInjectedMessages([]harness.MessageWithID{{ID: "m1", Message: initial}}); err != nil {
		t.Fatalf("expected valid injected mcp instructions, got %v", err)
	}

	if _, _, changed := RenderHarnessMCPInstructionsDelta(initial.Source.MCPServers, v1); changed {
		t.Fatal("expected unchanged mcp instructions to emit no delta")
	}

	v2 := []sessioncontract.HarnessMCPServerInstruction{
		{ServerName: "alpha", Instructions: "Call init first."},
		{ServerName: "beta", Instructions: "Use v2 routing code."},
	}
	updated, digest2, ok := RenderHarnessMCPInstructionsDelta(initial.Source.MCPServers, v2)
	if !ok || digest2 == "" || !updated.Source.Update {
		t.Fatalf("expected update delta, got ok=%t msg=%+v", ok, updated)
	}
	if !strings.Contains(updated.Text, `The earlier instructions supplied by MCP server "beta" no longer apply.`) ||
		!strings.Contains(updated.Text, "### MCP server: beta\n\nUse v2 routing code.") ||
		strings.Contains(updated.Text, "### MCP server: alpha") {
		t.Fatalf("unexpected update delta text:\n%s", updated.Text)
	}

	retired, digest3, ok := RenderHarnessMCPInstructionsDelta(updated.Source.MCPServers, nil)
	if !ok || digest3 == "" || !retired.Source.Update || len(retired.Source.MCPServers) != 0 {
		t.Fatalf("expected retirement delta, got ok=%t msg=%+v", ok, retired)
	}
	if !strings.Contains(retired.Text, `The earlier instructions supplied by MCP server "alpha" no longer apply.`) ||
		!strings.Contains(retired.Text, `The earlier instructions supplied by MCP server "beta" no longer apply.`) ||
		strings.Contains(retired.Text, "### MCP server:") {
		t.Fatalf("unexpected retirement text:\n%s", retired.Text)
	}
	if err := validateHarnessInjectedMessages([]harness.MessageWithID{{ID: "m3", Message: retired}}); err != nil {
		t.Fatalf("expected valid retirement message, got %v", err)
	}

	invalid := harness.UserMessage{
		Text:   "<system-reminder>empty</system-reminder>",
		Source: &harness.UserMessageSource{Kind: harness.MessageSourceMCPInstructions},
	}
	if err := validateHarnessInjectedMessages([]harness.MessageWithID{{ID: "bad", Message: invalid}}); err == nil {
		t.Fatal("expected empty non-update mcp instructions rejected")
	}
}

func TestFormatHarnessMCPResultAndMarshalPayload(t *testing.T) {
	okText := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"line 1"},{"type":"text","text":"line 2"}]}`), "")
	if okText.Failed || okText.Text != "line 1\nline 2" {
		t.Fatalf("unexpected text result: %+v", okText)
	}

	structured := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[],"structuredContent":{"count":3}}`), "")
	if structured.Failed || structured.Text != `{"count":3}` {
		t.Fatalf("unexpected structuredContent result: %+v", structured)
	}

	nonText := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"audio","data":"AAAA"}]}`), "")
	if !nonText.Failed || !strings.Contains(nonText.Text, "unsupported non-text content") {
		t.Fatalf("expected non-text rejection, got %+v", nonText)
	}

	const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	validImage := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"caption"},{"type":"image","data":"`+tinyPNG+`","mimeType":"image/png"}]}`), "")
	if validImage.Failed || validImage.Text != "caption" || len(validImage.Media) != 1 || validImage.Media[0].MediaType != "image/png" || validImage.Media[0].Data != tinyPNG {
		t.Fatalf("expected valid image accepted, got %+v", validImage)
	}

	invalidImage := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"image","data":"AAAA"}]}`), "")
	if !invalidImage.Failed || !strings.Contains(invalidImage.Text, "invalid or unsupported image") {
		t.Fatalf("expected invalid image rejection, got %+v", invalidImage)
	}

	notForwarded := FormatHarnessMCPResult(db.HarnessMCPCallStateFailed, nil, "MCP tool call was not executed: tunnel offline")
	if !notForwarded.Failed || !strings.Contains(notForwarded.Text, "not executed") {
		t.Fatalf("expected not-executed wording, got %+v", notForwarded)
	}

	for _, tc := range []struct {
		state string
		want  string
	}{
		{db.HarnessMCPCallStateLost, "outcome is unknown"},
		{db.HarnessMCPCallStateExpired, "outcome is unknown"},
		{db.HarnessMCPCallStateCancelled, "interrupted"},
		{db.HarnessMCPCallStateAuthFailed, "authentication failed"},
	} {
		got := FormatHarnessMCPResult(tc.state, nil, "")
		if !got.Failed || !strings.Contains(got.Text, tc.want) {
			t.Fatalf("state=%s got=%+v want substring %q", tc.state, got, tc.want)
		}
	}

	expiredTimed := FormatHarnessMCPResultWithTiming(t.Context(), db.HarnessMCPCallStateExpired, nil, "", "mcp__demo__slow", "call-1", nil, "", 185200*time.Millisecond, 185*time.Second)
	if !expiredTimed.Failed || !strings.Contains(expiredTimed.Text, "after 3m5.2s (limit 185s)") || !strings.Contains(expiredTimed.Text, "outcome is unknown") || strings.Contains(expiredTimed.Text, "[wall_time:") {
		t.Fatalf("expiredTimed = %+v", expiredTimed)
	}

	mcpFast := FormatHarnessMCPResultWithTiming(t.Context(), db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`), "", "mcp__demo__fast", "call-2", nil, "", 29999*time.Millisecond, 185*time.Second)
	if mcpFast.Failed || mcpFast.Text != "ok" {
		t.Fatalf("mcpFast = %+v", mcpFast)
	}

	mcpSlowOK := FormatHarnessMCPResultWithTiming(t.Context(), db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`), "", "mcp__demo__slow", "call-3", nil, "", 35400*time.Millisecond, 185*time.Second)
	if mcpSlowOK.Failed || mcpSlowOK.Text != "ok\n[wall_time: 35.4s]" {
		t.Fatalf("mcpSlowOK = %+v", mcpSlowOK)
	}

	mcpSlowFail := FormatHarnessMCPResultWithTiming(t.Context(), db.HarnessMCPCallStateFailed, json.RawMessage(`{"content":[{"type":"text","text":"boom"}],"isError":true}`), "", "mcp__demo__slow", "call-4", nil, "", 62000*time.Millisecond, 185*time.Second)
	if !mcpSlowFail.Failed || mcpSlowFail.Text != "boom\n[wall_time: 1m2.0s]" {
		t.Fatalf("mcpSlowFail = %+v", mcpSlowFail)
	}

	mcpSlowHuge := FormatHarnessMCPResultWithTiming(t.Context(), db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"`+strings.Repeat("z", sessioncontract.HarnessToolResultMaxBytes+1024)+`"}]}`), "", "mcp__demo__huge", "call-5", nil, "", 40*time.Second, 185*time.Second)
	if mcpSlowHuge.Failed || !strings.Contains(mcpSlowHuge.Text, "[Tool result truncated]") || !strings.HasSuffix(mcpSlowHuge.Text, "\n[wall_time: 40.0s]") {
		t.Fatalf("mcpSlowHuge tail = %q", mcpSlowHuge.Text[max(0, len(mcpSlowHuge.Text)-80):])
	}

	nulText := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":"NUL-HEAD\u0000NUL-TAIL"}]}`), "")
	if nulText.Failed || strings.ContainsRune(nulText.Text, '\x00') || nulText.Text != "NUL-HEADNUL-TAIL" {
		t.Fatalf("expected NUL bytes stripped cleanly, got %+v", nulText)
	}

	emptyTextBlock := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[{"type":"text","text":""}]}`), "")
	if emptyTextBlock.Failed || emptyTextBlock.Text != "" {
		t.Fatalf("expected explicit empty text block preserved as empty string, got %+v", emptyTextBlock)
	}

	noBlocks := FormatHarnessMCPResult(db.HarnessMCPCallStateSucceeded, json.RawMessage(`{"content":[]}`), "")
	if noBlocks.Failed || noBlocks.Text != "(no output)" {
		t.Fatalf("expected empty content array to fall back to (no output), got %+v", noBlocks)
	}

	huge := strings.Repeat("a", sessioncontract.HarnessToolResultMaxBytes+2048)
	truncated := truncateHarnessMCPOutput(huge)
	if len(truncated) > sessioncontract.HarnessToolResultMaxBytes || !strings.HasSuffix(truncated, "[Tool result truncated]") {
		t.Fatalf("expected truncated output <= %d, got len=%d", sessioncontract.HarnessToolResultMaxBytes, len(truncated))
	}

	raw, err := marshalHarnessToolResultPayload("cs_1", "thr_1", db.HarnessTool{
		UUID:   "tool-uuid",
		CallID: "mcptoolu_1",
		Name:   "mcp__github__list_issues",
	}, okText)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "agent.mcp_tool_result" || decoded["mcp_tool_use_id"] == "" {
		t.Fatalf("unexpected payload: %s", raw)
	}
	if _, hasLegacy := decoded["tool_use_id"]; hasLegacy {
		t.Fatalf("unexpected tool_use_id in agent.mcp_tool_result: %s", raw)
	}
}
