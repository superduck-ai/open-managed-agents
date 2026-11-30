package sessions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestValidateHarnessInputsSizeLimit(t *testing.T) {
	session := db.Session{ExecutionRuntime: sessioncontract.CloudHarnessRuntime}
	prefix := `{"type":"user.message","content":[{"type":"text","text":"`
	suffix := `"}]}`
	maxText := strings.Repeat("a", sessioncontract.HarnessInputMaxBytes-len(prefix)-len(suffix))
	validEvent := db.SessionEvent{EventType: "user.message", Payload: json.RawMessage(prefix + maxText + suffix)}
	if len(validEvent.Payload) != sessioncontract.HarnessInputMaxBytes {
		t.Fatalf("payload len = %d, want %d", len(validEvent.Payload), sessioncontract.HarnessInputMaxBytes)
	}
	if err := validateHarnessInputs(session, []db.SessionEvent{validEvent}); err != nil {
		t.Fatalf("max-size input rejected: %v", err)
	}
	oversizedEvent := db.SessionEvent{EventType: "user.message", Payload: json.RawMessage(prefix + maxText + "x" + suffix)}
	err := validateHarnessInputs(session, []db.SessionEvent{oversizedEvent})
	if err == nil || !strings.Contains(err.Error(), "512 KiB") {
		t.Fatalf("oversized input err = %v, want 512 KiB error", err)
	}
}
