package toolcontrol_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent/toolcontrol"
)

type fakeController struct {
	lastSend      subagent.SendRequest
	lastInterrupt subagent.InterruptRequest
	sendRes       subagent.DispatchResult
	sendErr       error
	listRes       subagent.ListResult
	listErr       error
	interruptErr  error
}

func (c *fakeController) SendMessage(_ context.Context, req subagent.SendRequest) (subagent.DispatchResult, error) {
	c.lastSend = req
	if c.sendErr != nil {
		return subagent.DispatchResult{}, c.sendErr
	}
	return c.sendRes, nil
}

func (c *fakeController) ListAgents(context.Context, subagent.ListRequest) (subagent.ListResult, error) {
	if c.listErr != nil {
		return subagent.ListResult{}, c.listErr
	}
	return c.listRes, nil
}

func (c *fakeController) Interrupt(_ context.Context, req subagent.InterruptRequest) error {
	c.lastInterrupt = req
	return c.interruptErr
}

func TestToolControlDispatchAndInterrupt(t *testing.T) {
	ctrl := &fakeController{
		sendRes: subagent.ParkedResult("sthr_child_1"),
		listRes: subagent.ListResult{
			Active: 1,
			Limit:  25,
			Agents: []subagent.AgentSummary{
				{Agent: "sthr_child_1", Name: "researcher", Status: "idle"},
			},
		},
	}
	cfg := toolcontrol.Config{
		Controller:      ctrl,
		EnableInterrupt: true,
		IncludeIdentity: true,
		ContextOrder:    120,
		ResolveScope: func(context.Context) toolcontrol.Scope {
			return toolcontrol.Scope{ThreadID: "root", SelfName: subagent.RootAgentName}
		},
	}
	ext, err := toolcontrol.New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	step := pipeline.Tools().Snapshot()
	for _, name := range []string{"send_message", "list_agents", "interrupt_agent"} {
		if _, ok := step.Lookup(name); !ok {
			t.Fatalf("missing tool %q", name)
		}
	}
	assembled, err := pipeline.AssemblePrompt(t.Context(), harness.PromptAssembleInput{
		ThreadID: "root",
		Tools:    step,
	})
	if err != nil || !strings.Contains(assembled.RuntimeReminder, `Your name is "lead".`) {
		t.Fatalf("unexpected identity context: %q, %v", assembled.RuntimeReminder, err)
	}

	listed, err := toolcontrol.Dispatch(t.Context(), cfg, toolcontrol.ToolListAgents, "call_list", json.RawMessage(`{}`), toolcontrol.Scope{ThreadID: "root"})
	if err != nil || listed.Kind != subagent.DispatchImmediate || listed.ToolResult.Failed {
		t.Fatalf("list_agents = %+v, %v", listed, err)
	}
	var decoded subagent.ListResult
	if err := json.Unmarshal([]byte(listed.ToolResult.Text), &decoded); err != nil {
		t.Fatalf("decode list_agents output: %v", err)
	}
	if decoded.Active != 1 || decoded.Limit != 25 || len(decoded.Agents) != 1 || decoded.Agents[0].Agent != "sthr_child_1" {
		t.Fatalf("list_agents decoded = %+v", decoded)
	}

	sent, err := toolcontrol.Dispatch(t.Context(), cfg, toolcontrol.ToolSendMessage, "call_send", json.RawMessage(`{"agent":" sthr_child_1 ","message":"Follow up\n"}`), toolcontrol.Scope{ThreadID: "root"})
	if err != nil || sent.Kind != subagent.DispatchParked || sent.ChildThreadID != "sthr_child_1" {
		t.Fatalf("send_message = %+v, %v", sent, err)
	}
	if ctrl.lastSend.TargetAgentID != "sthr_child_1" || ctrl.lastSend.Message != "Follow up\n" {
		t.Fatalf("lastSend = %+v", ctrl.lastSend)
	}

	interrupted, err := toolcontrol.Dispatch(t.Context(), cfg, toolcontrol.ToolInterruptAgent, "call_int", json.RawMessage(`{"agent":" sthr_child_1 "}`), toolcontrol.Scope{ThreadID: "root"})
	if err != nil || interrupted.Kind != subagent.DispatchImmediate || interrupted.ToolResult.Failed {
		t.Fatalf("interrupt_agent = %+v, %v", interrupted, err)
	}
	if ctrl.lastInterrupt.TargetAgentID != "sthr_child_1" || !strings.Contains(interrupted.ToolResult.Text, "interrupt requested for agent sthr_child_1") {
		t.Fatalf("interrupt mismatch: req=%+v text=%q", ctrl.lastInterrupt, interrupted.ToolResult.Text)
	}

	ctrl.interruptErr = subagent.NewError(subagent.ErrCodeUnknownAgent, "Unknown or archived subagent thread.")
	failedInt, err := toolcontrol.Dispatch(t.Context(), cfg, toolcontrol.ToolInterruptAgent, "call_int_bad", json.RawMessage(`{"agent":"sthr_missing"}`), toolcontrol.Scope{ThreadID: "root"})
	if err != nil || failedInt.Kind != subagent.DispatchImmediate || !failedInt.ToolResult.Failed {
		t.Fatalf("unknown interrupt should return failed tool result: %+v, %v", failedInt, err)
	}
}
