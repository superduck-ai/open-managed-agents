package sessions

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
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

func TestFinishSessionRemovalPurgesHarnessOnlyWhenSessionRetired(t *testing.T) {
	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var purgedSessions []string
	var purgedThreads []string
	var controls []db.HarnessControlSignal
	codeService := codesessions.NewServiceWithCredentials(nil, credentials, slog.New(slog.DiscardHandler)).
		WithHarnessSessionPurger(func(_ context.Context, sessionUUID string) error {
			purgedSessions = append(purgedSessions, sessionUUID)
			return nil
		}).
		WithHarnessThreadPurger(func(_ context.Context, sessionUUID, threadUUID string) error {
			purgedThreads = append(purgedThreads, sessionUUID+":"+threadUUID)
			return nil
		}).
		WithHarnessControlPublisher(func(_ context.Context, signal db.HarnessControlSignal) error {
			controls = append(controls, signal)
			return nil
		})
	handler := &Handler{codeSessions: codeService, logger: slog.New(slog.DiscardHandler)}
	session := db.Session{
		UUID:             uuid.NewString(),
		ExternalID:       "sesn_harness_purge",
		WorkspaceUUID:    uuid.NewString(),
		ExecutionRuntime: sessioncontract.CloudHarnessRuntime,
	}
	childThreadUUID := uuid.NewString()

	handler.finishSessionRemoval(t.Context(), db.SessionRemoval{Session: session, SessionRetired: false, ArchivedThreadUUID: childThreadUUID})
	if len(purgedSessions) != 0 {
		t.Fatalf("archiving a non-retiring thread purged harness session: %v", purgedSessions)
	}
	if len(purgedThreads) != 1 || purgedThreads[0] != session.UUID+":"+childThreadUUID {
		t.Fatalf("archiving child thread purge = %v, want [%s:%s]", purgedThreads, session.UUID, childThreadUUID)
	}
	wantChildControl := db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonThreadArchived,
		SessionUUID: session.UUID,
		ThreadUUID:  childThreadUUID,
	}
	if len(controls) != 1 || controls[0] != wantChildControl {
		t.Fatalf("archiving child thread control = %+v, want [%+v]", controls, wantChildControl)
	}

	handler.finishSessionRemoval(t.Context(), db.SessionRemoval{Session: session, SessionRetired: true})
	if len(purgedSessions) != 1 || purgedSessions[0] != session.UUID {
		t.Fatalf("retiring session purge = %v, want [%s]", purgedSessions, session.UUID)
	}
	wantSessionControl := db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonSessionTerminated,
		SessionUUID: session.UUID,
	}
	if len(controls) != 2 || controls[1] != wantSessionControl {
		t.Fatalf("retiring session control = %+v, want second [%+v]", controls, wantSessionControl)
	}
}
