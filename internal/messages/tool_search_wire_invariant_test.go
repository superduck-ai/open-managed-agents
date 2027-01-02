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

func mustFieldSpan(t *testing.T, body []byte, key string) []byte {
	t.Helper()
	start, end, ok, err := locateTopLevelFieldSpan(body, key)
	if err != nil || !ok {
		t.Fatalf("locate %q: ok=%v err=%v", key, ok, err)
	}
	return body[start:end]
}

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
	origTools := mustFieldSpan(t, body, "tools")
	if got := mustFieldSpan(t, expanded, "tools"); !bytes.Equal(origTools, got) {
		t.Fatalf("tools bytes drifted:\nwant: %s\ngot:  %s", origTools, got)
	}
	if want, got := mustFieldSpan(t, body, "system"), mustFieldSpan(t, expanded, "system"); !bytes.Equal(want, got) {
		t.Fatalf("system bytes drifted:\nwant: %s\ngot:  %s", want, got)
	}
	replaced, err := llmproviders.ReplaceRequestModel(expanded, "claude-sonnet-4-6-20260401")
	if err != nil {
		t.Fatalf("ReplaceRequestModel error = %v", err)
	}
	if sha256.Sum256(origTools) != sha256.Sum256(mustFieldSpan(t, replaced, "tools")) {
		t.Fatal("tools SHA256 changed across file expansion + model replacement")
	}

	neverLoad := func(string) (messageFileContent, *httpapi.Error) {
		t.Fatal("loader must not be called")
		return messageFileContent{}, nil
	}
	for _, dupBody := range []string{
		`{"model":"m","messages":[],"messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":"safe","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"a","content":[{"type":"document","source":{"type":"file","file_id":"file_owned"}}]}]}]}`,
	} {
		if _, err := resolveMessageFileReferences([]byte(dupBody), neverLoad); err == nil || err.Status != http.StatusBadRequest {
			t.Fatalf("duplicate key not rejected: %v", err)
		}
	}

	emptyMessages := []byte(`{"model":"m","tools":` + toolsRaw + `,"messages":[]}`)
	if out, err := resolveMessageFileReferences(emptyMessages, neverLoad); err != nil || !bytes.Equal(out, emptyMessages) {
		t.Fatalf("empty messages mutated or errored: err=%v", err)
	}

	nested := []byte(`{"model":"m","tools":` + toolsRaw + `,"messages":[{"role":"user","content":"quote \"escaped\" \\ and {braces} 中文"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","meta":{"nested":{"a":"\"b\""}},"content":[{"type":"document","title":"t","source":{"type":"file","file_id":"file_owned"}}]}]}]}`)
	nestedOut, nestedErr := resolveMessageFileReferences(nested, func(string) (messageFileContent, *httpapi.Error) {
		return messageFileContent{mediaType: "text/plain", data: []byte("ok <nested> & 中文")}, nil
	})
	if nestedErr != nil || !bytes.Equal(origTools, mustFieldSpan(t, nestedOut, "tools")) {
		t.Fatalf("nested escaped expansion failed or drifted: err=%v", nestedErr)
	}
}

func TestToolSearchResponsesUsageHandlesClientSearchCallObjectArguments(t *testing.T) {
	payload := []byte(`{"id":"resp_1","status":"completed","usage":{"input_tokens":1200,"output_tokens":45,"input_tokens_details":{"cached_tokens":900}},"output":[{"id":"item_ts_1","type":"tool_search_call","execution":"client","call_id":"call_ts_1","status":"completed","arguments":{"query":"查工单"}},{"id":"item_fc_1","type":"function_call","call_id":"call_fc_1","name":"mcp__jira__get_ticket","arguments":"{\"id\":\"T-7\"}"}]}`)
	parsed, _, terminal, err := billing.ParseResponse(payload, false)
	if err != nil || !terminal {
		t.Fatalf("ParseResponse failed: err=%v terminal=%v", err, terminal)
	}
	usage, valid := parsed.Usage.BillingUsage()
	if !valid || usage.InputTokens == nil || *usage.InputTokens != 300 || usage.CacheReadTokens == nil || *usage.CacheReadTokens != 900 {
		t.Fatalf("unexpected billing usage: %+v valid=%v", usage, valid)
	}

	obs := &responseObservation{}
	(&responsesObservation{}).observe(obs, payload)
	if obs.malformed || !obs.complete || obs.stopReason != "tool_use" || len(obs.result.ToolUseIDs) != 1 || obs.result.ToolUseIDs[0] != "call_fc_1" {
		t.Fatalf("unexpected responses observation: malformed=%v complete=%v stop=%q ids=%v", obs.malformed, obs.complete, obs.stopReason, obs.result.ToolUseIDs)
	}

	badFuncCall := []byte(`{"id":"resp_2","status":"completed","usage":{"input_tokens":10,"output_tokens":5},"output":[{"id":"item_fc_bad","type":"function_call","call_id":"call_bad","name":"mcp__jira__get_ticket","arguments":{"id":"T-7"}}]}`)
	if _, _, _, err := billing.ParseResponse(badFuncCall, false); err == nil {
		t.Fatal("non-string function_call arguments must still be rejected")
	}
}
