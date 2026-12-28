package codesessions

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessSandboxToolsFollowBrainCatalog(t *testing.T) {
	tools, err := HarnessSandboxTools(db.Session{AgentSnapshot: json.RawMessage(`{"tools":[]}`)})
	if err != nil || len(tools) != 0 {
		t.Fatalf("unconfigured sandbox tools were offered: %+v, %v", tools, err)
	}

	tools, err = HarnessSandboxTools(db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{
		"type":"agent_toolset_20260401",
		"default_config":{"enabled":false},
		"configs":[
			{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}},
			{"name":"read","enabled":true,"permission_policy":{"type":"always_allow"}}
		]
	}]}`)})
	if err != nil || len(tools) != 1 || tools[0].Name != "Read" || tools[0].RemoteName != "read" || !json.Valid(tools[0].InputSchema) {
		t.Fatalf("sandbox tools did not follow the configured policies: %+v, %v", tools, err)
	}
}

func TestHarnessBashApproval(t *testing.T) {
	for _, tc := range []struct {
		policy   resolvedToolPermission
		decision string
		want     bool
	}{
		{resolvedToolPermissionAsk, "", false}, {resolvedToolPermissionAllow, "deny", false}, {resolvedToolPermissionDeny, "allow", false},
		{resolvedToolPermissionAsk, "allow", true}, {resolvedToolPermissionAuto, "allow", true}, {resolvedToolPermissionAllow, "", true},
	} {
		if got := harnessPermissionAllowsExecution(tc.policy, tc.decision); got != tc.want {
			t.Errorf("policy %s, decision %q: got %t", tc.policy, tc.decision, got)
		}
	}
	session := db.Session{AgentSnapshot: json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"bash","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)}
	tools, err := HarnessModelTools(session)
	if err != nil || len(tools) != 1 || tools[0].Name != "Bash" {
		t.Fatalf("model tools: %+v, %v", tools, err)
	}
}

func TestHarnessSandboxOutcome(t *testing.T) {
	lost := harnessSandboxResult(db.SandboxToolCall{State: "lost"})
	if !lost.Failed || lost.Text == "" {
		t.Fatalf("lost call has no error: %+v", lost)
	}
	const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	invalidImage := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"image"}]}`)})
	if !invalidImage.Failed {
		t.Fatalf("invalid image result passed as text: %+v", invalidImage)
	}
	validImage := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"image","data":"` + tinyPNG + `","mimeType":"image/png"}]}`)})
	if validImage.Failed || len(validImage.Media) != 1 || validImage.Media[0].MediaType != "image/png" || validImage.Media[0].Data != tinyPNG {
		t.Fatalf("valid image result = %+v", validImage)
	}
	payload, err := marshalHarnessToolResultPayload("cs_1", "root", db.HarnessTool{UUID: "tool-1", CallID: "call-1", Name: "Read"}, validImage)
	if err != nil || !strings.Contains(string(payload), `"type":"image"`) || !strings.Contains(string(payload), `"media_type":"image/png"`) {
		t.Fatalf("marshalHarnessToolResultPayload(image) = (%s, %v)", payload, err)
	}
	success := harnessSandboxResult(db.SandboxToolCall{State: "succeeded", Result: json.RawMessage(`{"content":[{"type":"text","text":"hello"}]}`)})
	if success.Failed || success.Text != "hello" {
		t.Fatalf("unexpected tool result: %+v", success)
	}
}

func TestHarnessBashKeepsSandboxDiagnostics(t *testing.T) {
	stdout := "hello\n"
	success := `{"stdout":"hello\n","stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false}`
	for _, test := range []struct {
		name, tool, state, preview, metadata, summary, want string
	}{
		{"failed call", "bash", "failed", stdout, success, success, stdout},
		{"nonzero exit", "bash", "failed", stdout, strings.Replace(success, `"exit_code":0`, `"exit_code":1`, 1), "", stdout + "\n[Exit code: 1]"},
		{"truncated stdout", "bash", "succeeded", stdout, strings.Replace(success, `"stdout_truncated":false`, `"stdout_truncated":true`, 1), "", stdout},
		{"stderr", "bash", "succeeded", stdout, strings.Replace(success, `"stderr":""`, `"stderr":"warning"`, 1), "", stdout + "\nstderr:\nwarning"},
		{"stderr and nonzero exit", "bash", "failed", stdout, strings.Replace(strings.Replace(success, `"stderr":""`, `"stderr":"warning"`, 1), `"exit_code":0`, `"exit_code":1`, 1), "", "hello\n\nstderr:\nwarning\n[Exit code: 1]"},
		{"empty stdout with stderr and nonzero exit", "bash", "failed", "(no output)", strings.Replace(strings.Replace(strings.Replace(success, `"stdout":"hello\n"`, `"stdout":""`, 1), `"stderr":""`, `"stderr":"command not found\n"`, 1), `"exit_code":0`, `"exit_code":127`, 1), "", "stderr:\ncommand not found\n\n[Exit code: 127]"},
		{"empty stdout with nonzero exit", "bash", "failed", "(no output)", strings.Replace(strings.Replace(success, `"stdout":"hello\n"`, `"stdout":""`, 1), `"exit_code":0`, `"exit_code":1`, 1), "", "[Exit code: 1]"},
		{"stdout contains same text as stderr", "bash", "succeeded", "warning\n", strings.Replace(strings.Replace(success, `"stdout":"hello\n"`, `"stdout":"warning\n"`, 1), `"stderr":""`, `"stderr":"warning"`, 1), "", "warning\n\nstderr:\nwarning"},
		{"formatted legacy preview keeps stderr untouched and avoids duplicate exit code", "bash", "failed", "hello\n\nstderr:\nwarn\n[Exit code: 1]", strings.Replace(strings.Replace(success, `"stderr":""`, `"stderr":"tail warn"`, 1), `"exit_code":0`, `"exit_code":1`, 1), "", "hello\n\nstderr:\nwarn\n[Exit code: 1]"},
		{"formatted legacy preview missing exit code appends exit code only", "bash", "failed", "hello (truncated)\nstderr:\nwarn", strings.Replace(strings.Replace(success, `"stderr":""`, `"stderr":"tail warn"`, 1), `"exit_code":0`, `"exit_code":12`, 1), "", "hello (truncated)\nstderr:\nwarn\n[Exit code: 12]"},
		{"exit code substring boundary", "bash", "failed", "exit code 12", strings.Replace(success, `"exit_code":0`, `"exit_code":1`, 1), "", "exit code 12\n[Exit code: 1]"},
		{"execution error", "bash", "failed", stdout, strings.Replace(success, `"stderr":""`, `"stderr":"","error":"pipe timeout"`, 1), "", stdout + "\n[execution error: pipe timeout]"},
		{"stdout error", "bash", "failed", stdout, strings.Replace(success, `"stderr":""`, `"stderr":"","stdout_error":"read failed"`, 1), "", stdout + "\n[execution error: read failed]"},
		{"stderr error", "bash", "failed", stdout, strings.Replace(success, `"stderr":""`, `"stderr":"","stderr_error":"stderr read failed"`, 1), "", stdout + "\n[execution error: stderr read failed]"},
		{"rawOutput bypasses summary stripping", "bash", "succeeded", stdout, strings.Replace(success, `"stderr":""`, `"stderr":"","rawOutput":"raw"`, 1), "", stdout + "\n" + strings.Replace(success, `"stderr":""`, `"stderr":"","rawOutput":"raw"`, 1)},
		{"mismatched summary", "bash", "succeeded", stdout, success, `{"stdout":"different"}`, stdout + "\n" + `{"stdout":"different"}`},
		{"missing status", "bash", "succeeded", stdout, `{"stdout":"hello\n"}`, "", stdout + "\n" + `{"stdout":"hello\n"}`},
		{"other tool", "read", "succeeded", stdout, success, success, stdout + "\n" + success},
	} {
		t.Run(test.name, func(t *testing.T) {
			summary := test.summary
			if summary == "" {
				summary = test.metadata
			}
			call := sandboxBashTestCall(t, test.tool, test.state, test.preview, test.metadata, summary)
			got := harnessSandboxResult(call)
			if got.Text != test.want || got.Failed != (test.state == "failed") {
				t.Fatalf("got = %+v, want text %q", got, test.want)
			}
		})
	}
	t.Run("single block new sandbox format not re-appended", func(t *testing.T) {
		preview := "formatted output\nstderr:\nshort err\n"
		metadata := `{"stdout":"formatted output\n","stderr":"tail","exit_code":1,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false}`
		result, err := json.Marshal(struct {
			Content           []ModelRequestContent `json:"content"`
			StructuredContent json.RawMessage       `json:"structuredContent"`
		}{
			Content:           []ModelRequestContent{{Type: "text", Text: &preview}},
			StructuredContent: json.RawMessage(metadata),
		})
		if err != nil {
			t.Fatal(err)
		}
		got := harnessSandboxResult(db.SandboxToolCall{ToolName: "bash", State: "failed", Result: result})
		if got.Text != preview || !got.Failed {
			t.Fatalf("got = %+v, want text %q", got, preview)
		}
	})
	t.Run("strips summary before trailing note", func(t *testing.T) {
		metadata := strings.Replace(success, `"stdout_truncated":false`, `"stdout_truncated":true`, 1)
		note := "[executor shutdown]"
		result, err := json.Marshal(struct {
			Content           []ModelRequestContent `json:"content"`
			StructuredContent json.RawMessage       `json:"structuredContent"`
		}{
			Content:           []ModelRequestContent{{Type: "text", Text: &stdout}, {Type: "text", Text: &metadata}, {Type: "text", Text: &note}},
			StructuredContent: json.RawMessage(metadata),
		})
		if err != nil {
			t.Fatal(err)
		}
		got := harnessSandboxResult(db.SandboxToolCall{ToolName: "bash", State: "succeeded", Result: result})
		if got.Text != stdout+"\n"+note || got.Failed {
			t.Fatalf("got = %+v, want text %q", got, stdout+"\n"+note)
		}
	})
}

func TestHarnessBashProtectedFootersUnderSpillAndTruncation(t *testing.T) {
	largeStdout := strings.Repeat("o", sessioncontract.HarnessToolResultMaxBytes+4096)
	stdoutJSON, err := json.Marshal(largeStdout)
	if err != nil {
		t.Fatal(err)
	}
	metadata := `{"stdout":` + string(stdoutJSON) + `,"stderr":"fatal boom","exit_code":137,"error":"pipe closed","status":"completed","duration_ms":45000,"timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false}`
	call := sandboxBashTestCall(t, "bash", "failed", largeStdout, metadata, metadata)
	call.UUID = "call_footer_guard"

	truncated := harnessSandboxResult(call)
	if !truncated.Failed {
		t.Fatalf("expected failed result: %+v", truncated)
	}
	wantTail := "\n[Tool result truncated]\n[execution error: pipe closed]\n[Exit code: 137]\n[wall_time: 45.0s]"
	if !strings.HasSuffix(truncated.Text, wantTail) {
		t.Fatalf("expected protected footers preserved in order, got tail %q", truncated.Text[max(0, len(truncated.Text)-160):])
	}

	attachments := &recordingToolSpillAttachments{}
	spillStore := NewFilestoreToolSpillStore(attachments, "ws_1", "sess_1", nil)
	spilled := harnessSandboxResultWithSpill(t.Context(), call, spillStore, "sess_1")
	if !spilled.Failed {
		t.Fatalf("expected failed spilled result: %+v", spilled)
	}
	wantSpillTail := "\n[execution error: pipe closed]\n[Exit code: 137]\n[wall_time: 45.0s]"
	if !strings.HasSuffix(spilled.Text, wantSpillTail) || !strings.Contains(spilled.Text, "stderr:\nfatal boom") {
		t.Fatalf("expected stderr in spill preview and protected footers after preview, got tail %q", spilled.Text[max(0, len(spilled.Text)-200):])
	}
	if !strings.Contains(attachments.bodies["/tool_results/bash-call_footer_guard.txt"], "stderr:\nfatal boom") {
		t.Fatalf("expected spilled body to contain restored stderr")
	}
}

func TestHarnessBashPreservesExactStdout(t *testing.T) {
	for _, test := range []struct {
		name, stdout, preview string
	}{
		{"whitespace", " hello\n\n", " hello\n\n"},
		{"empty", "", "(no output)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, err := json.Marshal(test.stdout)
			if err != nil {
				t.Fatal(err)
			}
			execution := `"stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false`
			metadata := `{"stdout":` + string(stdout) + "," + execution + "}"
			reordered := "{" + execution + `,"stdout":` + string(stdout) + "}"
			call := sandboxBashTestCall(t, "bash", "succeeded", test.preview, metadata, reordered)
			if got := harnessSandboxResult(call); got.Failed || got.Text != test.stdout {
				t.Fatalf("tool result = %+v, want stdout %q", got, test.stdout)
			}
		})
	}
}

func sandboxBashTestCall(t *testing.T, tool, state, preview, metadata, summary string) db.SandboxToolCall {
	t.Helper()
	result, err := json.Marshal(struct {
		Content           []ModelRequestContent `json:"content"`
		StructuredContent json.RawMessage       `json:"structuredContent"`
	}{
		Content:           []ModelRequestContent{{Type: "text", Text: &preview}, {Type: "text", Text: &summary}},
		StructuredContent: json.RawMessage(metadata),
	})
	if err != nil {
		t.Fatal(err)
	}
	return db.SandboxToolCall{ToolName: tool, State: state, Result: result}
}

func TestHarnessChoiceToolUsesExistingQuestionEvent(t *testing.T) {
	isQuestion := func(tool sandboxtools.Definition) bool { return tool.Name == sessioncontract.HarnessAskUserQuestion }
	tools, err := HarnessModelTools(db.Session{})
	if err != nil || slices.ContainsFunc(tools, isQuestion) {
		t.Fatalf("question tool was offered without explicit permission: %v", err)
	}
	snapshot := json.RawMessage(`{"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"ask_user_question","enabled":true,"permission_policy":{"type":"always_ask"}}]}]}`)
	tools, err = HarnessModelTools(db.Session{AgentSnapshot: snapshot})
	if err != nil || !slices.ContainsFunc(tools, isQuestion) {
		t.Fatalf("enabled question tool is missing: %v", err)
	}
	for _, tool := range tools {
		if !json.Valid(tool.InputSchema) {
			t.Fatalf("invalid schema for %s", tool.Name)
		}
	}
	tool := ModelRequestToolUse{ID: "pick", Name: sessioncontract.HarnessAskUserQuestion,
		Input: json.RawMessage(`{"questions":[{"id":"color","question":"Pick a color","options":[{"label":"Blue"},{"label":"Green"}]},{"id":"tags","question":"Pick tags","multi_select":true,"options":[{"label":"Fast"},{"label":"Safe"}]},{"id":"notes","question":"Any notes?"}]}`)}
	if !validHarnessTools(ModelRequestResult{ToolUses: []ModelRequestToolUse{tool}, ToolUseIDs: []string{tool.ID}}) {
		t.Fatal("valid multi-question input was rejected")
	}
	duplicateIDTool := ModelRequestToolUse{ID: "dup", Name: sessioncontract.HarnessAskUserQuestion,
		Input: json.RawMessage(`{"questions":[{"id":"q1","question":"First?"},{"id":"q1","question":"Second?"}]}`)}
	if validHarnessTools(ModelRequestResult{ToolUses: []ModelRequestToolUse{duplicateIDTool}, ToolUseIDs: []string{duplicateIDTool.ID}}) {
		t.Fatal("duplicate question ids should be rejected")
	}
	request := &ModelRequest{CodeSessionID: "cse_test", harnessLease: &db.HarnessTurnLease{}}
	identity := toolIdentity{Kind: "agent_toolset", ToolName: "ask_user_question"}
	raw, err := modelToolUsePayload(request, tool, identity, resolvedToolPermissionAsk, false, time.Now().UTC())
	var event struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err != nil || json.Unmarshal(raw, &event) != nil || event.Type != "agent.custom_tool_use" || event.Name != sessioncontract.HarnessAskUserQuestion {
		t.Fatalf("question event was not published: %s, %v", raw, err)
	}
}

func TestHarnessToolOutcomeDenied(t *testing.T) {
	handler := &Handler{}
	withoutMessage, err := handler.harnessToolOutcome(t.Context(), db.CodeSession{}, db.SandboxToolCallScope{}, db.HarnessTool{
		Decision: "deny",
	}, db.HarnessTurnRef{})
	if err != nil || !withoutMessage.Failed || withoutMessage.Text != "The user denied this tool call." {
		t.Fatalf("denied tool without message = %+v, %v", withoutMessage, err)
	}
	withMessage, err := handler.harnessToolOutcome(t.Context(), db.CodeSession{}, db.SandboxToolCallScope{}, db.HarnessTool{
		Decision:    "deny",
		DenyMessage: "GATING_DONE",
	}, db.HarnessTurnRef{})
	if err != nil || !withMessage.Failed || withMessage.Text != "The user denied this tool call: GATING_DONE" {
		t.Fatalf("denied tool with message = %+v, %v", withMessage, err)
	}
}

func TestHarnessSandboxCancelledDeadlineAndUserInterrupt(t *testing.T) {
	userReason := "user"
	for _, reason := range []*string{nil, &userReason} {
		got := harnessSandboxResult(db.SandboxToolCall{
			ToolName:     "bash",
			State:        "cancelled",
			CancelReason: reason,
			Result:       json.RawMessage(`{"content":[{"type":"text","text":"partial output"}]}`),
		})
		if !got.Failed || got.Text != "Tool call interrupted." {
			t.Fatalf("user interrupt reason=%v got=%+v", reason, got)
		}
	}

	deadlineReason := "deadline"
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	end := start.Add(125 * time.Second)
	bashCall := sandboxBashTestCall(
		t,
		"bash",
		"cancelled",
		"step 1 done\nstep 2 done",
		`{"stdout":"step 1 done\nstep 2 done","stderr":"","exit_code":124,"status":"cancelled","timed_out":true,"cancelled":true,"stdout_truncated":false,"stderr_truncated":false}`,
		"",
	)
	bashCall.CancelReason = &deadlineReason
	bashCall.Input = json.RawMessage(`{"command":"sleep 300","timeout":120}`)
	bashCall.CreatedAt = start
	bashCall.FinishedAt = &end
	got := harnessSandboxResult(bashCall)
	if !got.Failed {
		t.Fatalf("expected failed deadline result: %+v", got)
	}
	if !strings.Contains(got.Text, "step 1 done\nstep 2 done") {
		t.Fatalf("expected partial output preserved, got %q", got.Text)
	}
	if !strings.Contains(got.Text, "timed out after 2m5.0s (limit 120s)") || !strings.Contains(got.Text, `on_timeout="background"`) {
		t.Fatalf("expected timeout notice with elapsed, limit, and background guidance, got %q", got.Text)
	}

	deadlineStderrMetadata := `{"stdout":"step 1\n","stderr":"retrying","exit_code":124,"status":"cancelled","timed_out":true,"cancelled":true,"stdout_truncated":false,"stderr_truncated":false}`
	deadlineWithStderr := sandboxBashTestCall(
		t,
		"bash",
		"cancelled",
		"step 1\n",
		deadlineStderrMetadata,
		deadlineStderrMetadata,
	)
	deadlineWithStderr.CancelReason = &deadlineReason
	deadlineWithStderr.Input = json.RawMessage(`{"command":"retry.sh","timeout":120}`)
	deadlineWithStderr.CreatedAt = start
	deadlineWithStderr.FinishedAt = &end
	gotStderr := harnessSandboxResult(deadlineWithStderr)
	if !gotStderr.Failed || !strings.HasPrefix(gotStderr.Text, "step 1\n\nstderr:\nretrying\n[Tool call timed out after 2m5.0s (limit 120s)") {
		t.Fatalf("unexpected deadline with stderr result: %q", gotStderr.Text)
	}
	if strings.Contains(gotStderr.Text, "[Exit code: 124]") || strings.Contains(gotStderr.Text, "[execution timed out;") {
		t.Fatalf("unexpected duplicate exit code or timeout notice: %q", gotStderr.Text)
	}

	timeoutMS := int64(30000)
	nonBash := harnessSandboxResult(db.SandboxToolCall{
		ToolName:     "grep",
		State:        "cancelled",
		CancelReason: &deadlineReason,
		TimeoutMS:    &timeoutMS,
	})
	if !nonBash.Failed || nonBash.Text != "[Tool call timed out (limit 30s).]" {
		t.Fatalf("unexpected non-bash deadline result: %+v", nonBash)
	}
	if strings.Contains(nonBash.Text, "The sandbox tool failed.") {
		t.Fatalf("unexpected generic failure text: %q", nonBash.Text)
	}
}

func TestHarnessSandboxDeadlineFooterPreservedUnderSpillTruncation(t *testing.T) {
	deadlineReason := "deadline"
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	end := start.Add(60 * time.Second)
	longOut := strings.Repeat("x", sessioncontract.HarnessToolResultMaxBytes+4096)
	raw, err := json.Marshal(struct {
		Content []ModelRequestContent `json:"content"`
	}{
		Content: []ModelRequestContent{{Type: "text", Text: &longOut}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := harnessSandboxResult(db.SandboxToolCall{
		ToolName:     "bash",
		State:        "cancelled",
		CancelReason: &deadlineReason,
		Input:        json.RawMessage(`{"command":"yes","timeout":60}`),
		Result:       raw,
		CreatedAt:    start,
		FinishedAt:   &end,
	})
	if !got.Failed {
		t.Fatalf("expected failed result: %+v", got)
	}
	if !strings.HasSuffix(got.Text, `or on_timeout="background".]`) {
		t.Fatalf("expected timeout footer preserved after truncation, got tail %q", got.Text[max(0, len(got.Text)-120):])
	}
	if !strings.Contains(got.Text, "[Tool result truncated]") {
		t.Fatalf("expected partial output truncated before footer")
	}
}

func TestHarnessSandboxSlowToolWallTime(t *testing.T) {
	base := `{"stdout":"done\n","stderr":"","exit_code":0,"status":"completed","timed_out":false,"cancelled":false,"stdout_truncated":false,"stderr_truncated":false`
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	fastMeta := base + `,"duration_ms":29999}`
	fast := sandboxBashTestCall(t, "bash", "succeeded", "done\n", fastMeta, fastMeta)
	fastEnd := start.Add(29999 * time.Millisecond)
	fast.CreatedAt, fast.FinishedAt = start, &fastEnd
	if got := harnessSandboxResult(fast); got.Failed || got.Text != "done\n" {
		t.Fatalf("fast command modified: %+v", got)
	}

	slowMeta := base + `,"duration_ms":192000}`
	slowWithDurationMS := sandboxBashTestCall(t, "bash", "succeeded", "done\n", slowMeta, slowMeta)
	wrongWallEnd := start.Add(5 * time.Second)
	slowWithDurationMS.CreatedAt, slowWithDurationMS.FinishedAt = start, &wrongWallEnd
	if got := harnessSandboxResult(slowWithDurationMS); got.Failed || got.Text != "done\n\n[wall_time: 3m12.0s]" {
		t.Fatalf("expected duration_ms preferred over timestamps, got %+v", got)
	}

	fallbackMeta := base + `}`
	fallback := sandboxBashTestCall(t, "bash", "succeeded", "done\n", fallbackMeta, fallbackMeta)
	fallbackEnd := start.Add(243500 * time.Millisecond)
	fallback.CreatedAt, fallback.FinishedAt = start, &fallbackEnd
	if got := harnessSandboxResult(fallback); got.Failed || got.Text != "done\n\n[wall_time: 4m3.5s]" {
		t.Fatalf("expected timestamp fallback, got %+v", got)
	}

	emptyMeta := strings.Replace(base, `"done\n"`, `""`, 1) + `,"duration_ms":30000}`
	emptySlow := sandboxBashTestCall(t, "bash", "succeeded", "(no output)", emptyMeta, emptyMeta)
	if got := harnessSandboxResult(emptySlow); got.Failed || got.Text != "[wall_time: 30.0s]" {
		t.Fatalf("empty slow stdout got %+v", got)
	}

	longOut := strings.Repeat("a", sessioncontract.HarnessToolResultMaxBytes+2048)
	rawLong, err := json.Marshal(struct {
		Content           []ModelRequestContent `json:"content"`
		StructuredContent json.RawMessage       `json:"structuredContent"`
	}{
		Content:           []ModelRequestContent{{Type: "text", Text: &longOut}},
		StructuredContent: json.RawMessage(`{"duration_ms":45200}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	gotLong := harnessSandboxResult(db.SandboxToolCall{ToolName: "bash", State: "succeeded", Result: rawLong})
	if !strings.HasSuffix(gotLong.Text, "\n[wall_time: 45.2s]") || !strings.Contains(gotLong.Text, "[Tool result truncated]") {
		t.Fatalf("expected wall_time footer preserved after truncation, got tail %q", gotLong.Text[max(0, len(gotLong.Text)-80):])
	}
}
