package codesessions

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sandboxCancellationNotice struct {
	Version       int                    `json:"version"`
	SandboxUUID   string                 `json:"sandbox_uuid"`
	Cancellations []toolCallCancellation `json:"cancellations"`
}

func cancellationSubject(codeSessionUUID string) string {
	return "oma.cs." + codeSessionUUID + ".cancels"
}

func (s *Service) WithToolCallNotifications(conn *nats.Conn) *Service {
	s.toolCallNotifications = conn
	return s
}

func (s *Service) PublishSandboxCancellations(ctx context.Context, stops []db.SandboxCancellation) {
	if len(stops) == 0 || s.toolCallNotifications == nil {
		return
	}
	type destination struct{ code, sandbox string }
	groups := make(map[destination][]toolCallCancellation)
	for _, stop := range stops {
		key := destination{stop.CodeSessionUUID, stop.SandboxUUID}
		groups[key] = append(groups[key], toolCallCancellation{CallUUID: stop.UUID, Attempt: stop.Attempt, Reason: stop.Reason})
	}
	for key, calls := range groups {
		data, err := json.Marshal(sandboxCancellationNotice{Version: 1, SandboxUUID: key.sandbox, Cancellations: calls})
		if err == nil {
			err = s.toolCallNotifications.Publish(cancellationSubject(key.code), data)
		}
		if err != nil {
			s.logger.WarnContext(ctx, "publish sandbox cancellations", "code_session_uuid", key.code, "error", err)
		}
	}
}

func matchingCancellations(data []byte, sandboxUUID string, watches []db.SandboxCallAttempt) []db.SandboxCallStop {
	var notice sandboxCancellationNotice
	if json.Unmarshal(data, &notice) != nil || notice.Version != 1 || notice.SandboxUUID != sandboxUUID {
		return nil
	}
	var stops []db.SandboxCallStop
	for _, call := range notice.Cancellations {
		if call.Reason != "user" && call.Reason != "deadline" {
			return nil
		}
		attempt := db.SandboxCallAttempt{UUID: call.CallUUID, Attempt: call.Attempt}
		stop := db.SandboxCallStop{SandboxCallAttempt: attempt, Reason: call.Reason}
		if slices.Contains(watches, attempt) && !slices.Contains(stops, stop) {
			stops = append(stops, stop)
		}
	}
	return stops
}
