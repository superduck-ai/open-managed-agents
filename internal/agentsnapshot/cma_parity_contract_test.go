package agentsnapshot

import (
	"encoding/json"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestFromAgentAndEnsureExecutionIdentity(t *testing.T) {
	raw, err := FromAgent(db.Agent{
		ExternalID:     "agent_snap_1",
		CurrentVersion: 1,
		Name:           "snap-agent",
		Model:          json.RawMessage(`{"id":"default/claude-sonnet-4-6","speed":"standard"}`),
		MCPServers:     json.RawMessage(`[]`),
		Metadata:       json.RawMessage(`{}`),
		Skills:         json.RawMessage(`[]`),
		Tools:          json.RawMessage(`[]`),
	})
	if err != nil {
		t.Fatalf("FromAgent: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if identity, ok := decoded["execution_identity"].(map[string]any); !ok || identity["type"] != "service_account" {
		t.Fatalf("snapshot execution_identity = %#v, want {\"type\":\"service_account\"}", decoded["execution_identity"])
	}

	for _, tc := range []struct {
		name         string
		in           json.RawMessage
		wantRaw      string
		wantIdentity string
	}{
		{name: "nil", in: nil, wantRaw: `{}`},
		{name: "empty", in: json.RawMessage{}, wantRaw: `{}`},
		{name: "null", in: json.RawMessage(`null`), wantRaw: `{}`},
		{name: "empty object", in: json.RawMessage(`{}`), wantRaw: `{}`},
		{name: "invalid json", in: json.RawMessage(`{bad`), wantRaw: `{bad`},
		{name: "inline thread", in: json.RawMessage(`{"type":"inline","name":"sub"}`), wantRaw: `{"type":"inline","name":"sub"}`},
		{name: "historical missing", in: json.RawMessage(`{"id":"a","type":"agent"}`), wantIdentity: "service_account"},
		{name: "explicit null", in: json.RawMessage(`{"id":"a","type":"agent","execution_identity":null}`), wantIdentity: "service_account"},
		{name: "already present", in: json.RawMessage(`{"id":"a","type":"agent","execution_identity":{"type":"custom"}}`), wantIdentity: "custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := append(json.RawMessage(nil), tc.in...)
			got := EnsureExecutionIdentity(tc.in)
			if len(got) > 0 && len(tc.in) > 0 && &got[0] == &tc.in[0] {
				t.Fatalf("EnsureExecutionIdentity aliased input buffer for %s", tc.name)
			}
			if string(tc.in) != string(orig) {
				t.Fatalf("EnsureExecutionIdentity mutated input %q -> %q", orig, tc.in)
			}
			if tc.wantRaw != "" {
				if string(got) != tc.wantRaw {
					t.Fatalf("got = %s, want %s", got, tc.wantRaw)
				}
				return
			}
			var obj map[string]any
			if err := json.Unmarshal(got, &obj); err != nil {
				t.Fatalf("unmarshal got: %v", err)
			}
			if id, ok := obj["execution_identity"].(map[string]any); !ok || id["type"] != tc.wantIdentity {
				t.Fatalf("execution_identity = %#v, want %q", obj["execution_identity"], tc.wantIdentity)
			}
		})
	}
}
