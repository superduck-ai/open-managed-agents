package sessions

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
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
	if len(controls) != 1 || !reflect.DeepEqual(controls[0], wantChildControl) {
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
	if len(controls) != 2 || !reflect.DeepEqual(controls[1], wantSessionControl) {
		t.Fatalf("retiring session control = %+v, want second [%+v]", controls, wantSessionControl)
	}
}

func TestResolveExecutionRuntime(t *testing.T) {
	cloudEnv := db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}
	localEnv := db.Environment{Config: json.RawMessage(`{"type":"local"}`)}

	enabledHandler := &Handler{cfg: config.Config{EnvironmentRunner: config.EnvironmentRunnerConfig{CloudHarness: true}}}
	disabledHandler := &Handler{cfg: config.Config{EnvironmentRunner: config.EnvironmentRunnerConfig{CloudHarness: false}}}

	cases := []struct {
		name    string
		handler *Handler
		env     db.Environment
		raw     string
		want    string
		wantErr error
	}{
		{name: "default_cloud_enabled", handler: enabledHandler, env: cloudEnv, raw: "", want: sessioncontract.CloudHarnessRuntime},
		{name: "default_local_enabled", handler: enabledHandler, env: localEnv, raw: "", want: ""},
		{name: "default_cloud_disabled", handler: disabledHandler, env: cloudEnv, raw: "", want: ""},
		{name: "null_uses_default", handler: enabledHandler, env: cloudEnv, raw: "null", want: sessioncontract.CloudHarnessRuntime},
		{name: "explicit_brain_when_cloud_harness_enabled", handler: enabledHandler, env: cloudEnv, raw: `"oma_brain_dsh"`, want: ""},
		{name: "explicit_cloud_harness_when_enabled", handler: enabledHandler, env: cloudEnv, raw: `"cloud_harness"`, want: sessioncontract.CloudHarnessRuntime},
		{name: "explicit_cloud_harness_when_disabled", handler: disabledHandler, env: cloudEnv, raw: `"cloud_harness"`, wantErr: errCloudHarnessDisabled},
		{name: "explicit_cloud_harness_on_non_cloud_env", handler: enabledHandler, env: localEnv, raw: `"cloud_harness"`, wantErr: errCloudHarnessRequiresCloudEnvironment},
		{name: "unknown_runtime", handler: enabledHandler, env: cloudEnv, raw: `"unknown"`, wantErr: errInvalidExecutionRuntime},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.handler.resolveExecutionRuntime(tc.env, json.RawMessage(tc.raw))
			if tc.wantErr != nil {
				if err != tc.wantErr {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.want {
				t.Fatalf("runtime = %q, want %q", got, tc.want)
			}
		})
	}
}

type harnessWakeCounts struct {
	turns       int
	resumes     int
	scope       db.HarnessTurnRef
	resumeScope db.HarnessTurnRef
}

func (c *harnessWakeCounts) TriggerHarnessSessionTurnDispatch(scope db.HarnessTurnRef) {
	c.turns++
	c.scope = scope
}
func (c *harnessWakeCounts) TriggerHarnessSessionWake(scope db.HarnessTurnRef) {
	c.resumes++
	c.resumeScope = scope
}

func TestWakeAfterHarnessCommit(t *testing.T) {
	idle := db.SessionEvent{EventType: "session.status_idle"}
	thread := db.SessionEvent{EventType: "session.thread_status_idle"}
	other := db.SessionEvent{EventType: "session.status_running"}
	for _, tc := range []struct {
		name   string
		events []db.SessionEvent
		want   harnessWakeCounts
	}{
		{"empty", nil, harnessWakeCounts{}},
		{"unrelated", []db.SessionEvent{other}, harnessWakeCounts{}},
		{"both", []db.SessionEvent{idle, thread}, harnessWakeCounts{turns: 1, resumes: 1}},
		{"repeated", []db.SessionEvent{thread, other, idle, thread, idle}, harnessWakeCounts{turns: 1, resumes: 1}},
		{"thread", []db.SessionEvent{thread}, harnessWakeCounts{turns: 1, resumes: 1}},
		{"session", []db.SessionEvent{idle, idle}, harnessWakeCounts{turns: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got harnessWakeCounts
			session := db.Session{OrganizationUUID: "org", WorkspaceUUID: "ws", UUID: "session"}
			wakeAfterHarnessCommit(&got, session, tc.events, true)
			if got.turns != 0 || got.resumes != tc.want.resumes {
				t.Fatalf("already dispatched: %+v", got)
			}
			got = harnessWakeCounts{}
			wakeAfterHarnessCommit(&got, session, tc.events, false)
			if tc.want.turns > 0 {
				tc.want.scope = db.HarnessTurnRef{OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUID: "session"}
			}
			if tc.want.resumes > 0 {
				tc.want.resumeScope = db.HarnessTurnRef{OrganizationUUID: "org", WorkspaceUUID: "ws", SessionUUID: "session"}
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestHarnessRootStartSession(t *testing.T) {
	h := &Handler{}
	lease := db.HarnessTurnLease{CodeSessionUUID: "code", Ref: db.HarnessTurnRef{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session"}}
	code := db.CodeSession{UUID: "code", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionUUID: "session", SessionExternalID: "ses_1"}
	for _, change := range []func(*db.CodeSession){
		func(c *db.CodeSession) { c.OrganizationUUID = "other" },
		func(c *db.CodeSession) { c.WorkspaceUUID = "other" },
		func(c *db.CodeSession) { c.UUID = "other" },
		func(c *db.CodeSession) { c.SessionUUID = "other" },
		func(c *db.CodeSession) { c.SessionExternalID = "" },
	} {
		wrong := code
		change(&wrong)
		if _, err := h.harnessModelSession(t.Context(), wrong, lease, db.HarnessModelStart); err != db.ErrWorkerEpochMismatch {
			t.Fatalf("scope mismatch: %v", err)
		}
	}
	got, err := h.harnessModelSession(t.Context(), code, lease, db.HarnessModelStart)
	if err != nil || got.UUID != code.SessionUUID || got.WorkspaceUUID != code.WorkspaceUUID || got.OrganizationUUID != code.OrganizationUUID || got.ExternalID != code.SessionExternalID {
		t.Fatalf("session scope %+v: %v", got, err)
	}
}

func TestHasSessionIdleEvent(t *testing.T) {
	if hasSessionIdleEvent([]db.SessionEvent{{EventType: "agent.tool_use"}, {EventType: "span.model_request_end"}}) {
		t.Fatal("hasSessionIdleEvent returned true without session.status_idle")
	}
	if !hasSessionIdleEvent([]db.SessionEvent{{EventType: "agent.tool_use"}, {EventType: "session.status_idle"}}) {
		t.Fatal("hasSessionIdleEvent returned false when session.status_idle was present")
	}
}
