package codesessions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestBashDispatchIdentity(t *testing.T) {
	const body = `{"command":"lark-cli","env":{"X":"keep","OMA_TOOL_CALL_ID":"fake","OMA_TOOL_CALL_UUID":"fake"},"timeout":13}`
	call := db.SandboxToolCall{ExternalID: "call", UUID: "uuid", ToolName: "read", ThreadID: "root", Input: []byte(body)}
	if string(sandboxDispatchInput(call)) != body {
		t.Fatal("unexpected identity for read")
	}
	call.ToolName = "bash"
	call.ThreadID = "child"
	if string(sandboxDispatchInput(call)) != body {
		t.Fatal("unexpected identity for child thread")
	}
	call.ThreadID = "root"
	for _, src := range []string{body, `{"command":"lark-cli"}`} {
		call.Input = []byte(src)
		var got struct {
			Env     map[string]string `json:"env"`
			Command string            `json:"command"`
			Timeout int               `json:"timeout"`
		}
		if err := json.Unmarshal(sandboxDispatchInput(call), &got); err != nil {
			t.Fatal(err)
		}
		if got.Command != "lark-cli" || got.Env["OMA_TOOL_CALL_ID"] != "call" || got.Env["OMA_TOOL_CALL_UUID"] != "uuid" || string(call.Input) != src {
			t.Fatalf("wrong dispatch: %+v", got)
		}
		if src == body && (got.Timeout != 13 || got.Env["X"] != "keep") {
			t.Fatal("input changed")
		}
	}
}

func TestNextTurnDoesNotWaitForRunningTool(t *testing.T) {
	h := Handler{}
	h.WithOAuthCredentials(func(_ context.Context, _ db.CodeSession, input OAuthRequest, _ func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
		if !input.NextTurn {
			t.Fatal("lost mode")
		}
		return json.RawMessage(`{"authorization_pending":true}`), nil
	})
	data, err := h.requestSandboxCredential(t.Context(), SessionCredentialClaims{}, db.CodeSession{}, OAuthRequest{NextTurn: true}, db.SandboxToolCall{})
	if err != nil || string(data) != `{"authorization_pending":true}` {
		t.Fatalf("%s %v", data, err)
	}
}
