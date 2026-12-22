package sessions

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func TestConsoleContextRequiresSessionAccess(t *testing.T) {
	h := &Handler{errorAdapter: httpapi.NewErrorAdapter(nil)}
	w := httptest.NewRecorder()
	h.ConsoleContext().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got status %d", w.Code)
	}
}

func TestConsoleContextUsage(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"oma_context_usage":null}`,
		`{"oma_context_usage":{"used":42,"capacity":100}}`,
		`{"oma_context_usage":{"used":42,"capacity":0,"system_tokens":1,"tools_tokens":0,"message_tokens":35}}`,
		`{"oma_context_usage":{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":-1,"message_tokens":35}}`,
		`{"oma_context_usage":{"used":9007199254740992,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35}}`,
	} {
		if got := consoleContextUsage(json.RawMessage(raw)); got != nil {
			t.Fatalf("unexpected context for %s", raw)
		}
	}

	raw := json.RawMessage(`{"model":"private","oma_context_usage":{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35,"prompt":"private"}}`)
	data, err := json.Marshal(consoleContextUsage(raw))
	if err != nil || string(data) != `{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35}` {
		t.Fatalf("unexpected console response %s, error %v", data, err)
	}
}
