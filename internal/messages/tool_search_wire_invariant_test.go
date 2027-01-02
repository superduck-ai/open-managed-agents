package messages

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestToolSearchWireInvariantPreservesToolsAndSystemBytesOnFileExpansion(t *testing.T) {
	toolsRaw := `[{"name":"mcp__jira__get_ticket","description":"查看<工单> & 详情 \"quoted\"","input_schema":{"type":"object","properties":{"id":{"type":"string"}}},"defer_loading":true},{"name":"tool_search","description":"搜索<能力> & 工具","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]`
	systemRaw := `[{"type":"text","text":"系统指令 <keep> & 保留中文","cache_control":{"type":"ephemeral"}}]`
	body := []byte(`{"model":"claude-sonnet-4-6","tools":` + toolsRaw + `,"system":` + systemRaw + `,"messages":[{"role":"user","content":[{"type":"text","text":"turn 0 <unchanged> & 中文"}]},{"role":"user","content":[{"type":"document","title":"spec","source":{"type":"file","file_id":"file_owned"}}]}]}`)

	expanded, apiErr := resolveMessageFileReferences(body, func(id string) (messageFileContent, *httpapi.Error) {
		if id != "file_owned" {
			t.Fatalf("unexpected file lookup %q", id)
		}
		return messageFileContent{mediaType: "text/plain", data: []byte("expanded <doc> & 中文")}, nil
	})
	if apiErr != nil {
		t.Fatalf("resolveMessageFileReferences error = %v", apiErr)
	}

	origToolsStart, origToolsEnd, ok, err := locateTopLevelFieldSpan(body, "tools")
	if err != nil || !ok {
		t.Fatalf("locate original tools: %v", err)
	}
	newToolsStart, newToolsEnd, ok, err := locateTopLevelFieldSpan(expanded, "tools")
	if err != nil || !ok {
		t.Fatalf("locate expanded tools: %v", err)
	}
	if !bytes.Equal(body[origToolsStart:origToolsEnd], expanded[newToolsStart:newToolsEnd]) {
		t.Fatalf("tools bytes drifted after file expansion:\nwant: %s\ngot:  %s", body[origToolsStart:origToolsEnd], expanded[newToolsStart:newToolsEnd])
	}

	origSysStart, origSysEnd, ok, err := locateTopLevelFieldSpan(body, "system")
	if err != nil || !ok {
		t.Fatalf("locate original system: %v", err)
	}
	newSysStart, newSysEnd, ok, err := locateTopLevelFieldSpan(expanded, "system")
	if err != nil || !ok {
		t.Fatalf("locate expanded system: %v", err)
	}
	if !bytes.Equal(body[origSysStart:origSysEnd], expanded[newSysStart:newSysEnd]) {
		t.Fatalf("system bytes drifted after file expansion:\nwant: %s\ngot:  %s", body[origSysStart:origSysEnd], expanded[newSysStart:newSysEnd])
	}

	replaced, replaceErr := llmproviders.ReplaceRequestModel(expanded, "claude-sonnet-4-6-20260401")
	if replaceErr != nil {
		t.Fatalf("ReplaceRequestModel error = %v", replaceErr)
	}
	repToolsStart, repToolsEnd, ok, err := locateTopLevelFieldSpan(replaced, "tools")
	if err != nil || !ok {
		t.Fatalf("locate model-replaced tools: %v", err)
	}
	if sha256.Sum256(body[origToolsStart:origToolsEnd]) != sha256.Sum256(replaced[repToolsStart:repToolsEnd]) {
		t.Fatalf("tools SHA256 changed across file expansion + model replacement")
	}

	dupBody := []byte(`{"model":"m","messages":[],"messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}`)
	_, dupErr := resolveMessageFileReferences(dupBody, func(string) (messageFileContent, *httpapi.Error) {
		t.Fatal("duplicate messages key must fail before file lookup")
		return messageFileContent{}, nil
	})
	if dupErr == nil || dupErr.Status != http.StatusBadRequest {
		t.Fatalf("duplicate top-level messages key not rejected: %v", dupErr)
	}

	dupContentBody := []byte(`{"model":"m","messages":[{"role":"user","content":"safe","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}`)
	if _, err := resolveMessageFileReferences(dupContentBody, func(string) (messageFileContent, *httpapi.Error) {
		t.Fatal("duplicate message content key must fail before file lookup")
		return messageFileContent{}, nil
	}); err == nil || err.Status != http.StatusBadRequest {
		t.Fatalf("duplicate content key not rejected: %v", err)
	}

	dupToolResultContent := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"a","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}]}`)
	if _, err := resolveMessageFileReferences(dupToolResultContent, func(string) (messageFileContent, *httpapi.Error) {
		t.Fatal("duplicate tool_result content key must fail before file lookup")
		return messageFileContent{}, nil
	}); err == nil || err.Status != http.StatusBadRequest {
		t.Fatalf("duplicate tool_result content key not rejected: %v", err)
	}

	emptyMessages := []byte(`{"model":"m","tools":` + toolsRaw + `,"messages":[]}`)
	if out, err := resolveMessageFileReferences(emptyMessages, func(string) (messageFileContent, *httpapi.Error) {
		t.Fatal("empty messages must not trigger file lookup")
		return messageFileContent{}, nil
	}); err != nil || !bytes.Equal(out, emptyMessages) {
		t.Fatalf("empty messages mutated or errored: err=%v", err)
	}

	nestedAndEscaped := []byte(`{"model":"m","tools":` + toolsRaw + `,"messages":[{"role":"user","content":"quote \"escaped\" \\ and {braces} 中文"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","meta":{"nested":{"a":"\"b\""}},"content":[{"type":"document","title":"t","source":{"type":"file","file_id":"file_owned"}}]}]}]}`)
	nestedOut, nestedErr := resolveMessageFileReferences(nestedAndEscaped, func(string) (messageFileContent, *httpapi.Error) {
		return messageFileContent{mediaType: "text/plain", data: []byte("ok <nested> & 中文")}, nil
	})
	if nestedErr != nil {
		t.Fatalf("nested escaped expansion failed: %v", nestedErr)
	}
	nestedToolsStart, nestedToolsEnd, ok, err := locateTopLevelFieldSpan(nestedOut, "tools")
	if err != nil || !ok || !bytes.Equal(body[origToolsStart:origToolsEnd], nestedOut[nestedToolsStart:nestedToolsEnd]) {
		t.Fatalf("tools bytes drifted on nested/escaped expansion: err=%v", err)
	}
}

func TestToolSearchResponsesUsageHandlesClientSearchCallObjectArguments(t *testing.T) {
	payload := []byte(`{"id":"resp_1","status":"completed","usage":{"input_tokens":1200,"output_tokens":45,"input_tokens_details":{"cached_tokens":900}},"output":[{"id":"item_ts_1","type":"tool_search_call","execution":"client","call_id":"call_ts_1","status":"completed","arguments":{"query":"查工单"}},{"id":"item_fc_1","type":"function_call","call_id":"call_fc_1","name":"mcp__jira__get_ticket","arguments":"{\"id\":\"T-7\"}"}]}`)

	parsed, _, terminal, err := billing.ParseResponse(payload, false)
	if err != nil || !terminal {
		t.Fatalf("ParseResponse failed for tool_search_call: err=%v terminal=%v", err, terminal)
	}
	usage, valid := parsed.Usage.BillingUsage()
	if !valid || usage.InputTokens == nil || *usage.InputTokens != 300 || usage.CacheReadTokens == nil || *usage.CacheReadTokens != 900 {
		t.Fatalf("unexpected billing usage: %+v valid=%v", usage, valid)
	}

	obs := &responseObservation{}
	(&responsesObservation{}).observe(obs, payload)
	if obs.malformed || !obs.complete {
		t.Fatalf("responsesObservation marked valid tool_search_call malformed=%v complete=%v", obs.malformed, obs.complete)
	}
	if obs.stopReason != "tool_use" {
		t.Fatalf("stopReason = %q, want tool_use", obs.stopReason)
	}
	if len(obs.result.ToolUseIDs) != 1 || obs.result.ToolUseIDs[0] != "call_fc_1" {
		t.Fatalf("ToolUseIDs = %v, want only business tool call_fc_1", obs.result.ToolUseIDs)
	}

	badFuncCall := []byte(`{"id":"resp_2","status":"completed","usage":{"input_tokens":10,"output_tokens":5},"output":[{"id":"item_fc_bad","type":"function_call","call_id":"call_bad","name":"mcp__jira__get_ticket","arguments":{"id":"T-7"}}]}`)
	if _, _, _, err := billing.ParseResponse(badFuncCall, false); err == nil {
		t.Fatal("non-string function_call arguments must still be rejected")
	}
}
