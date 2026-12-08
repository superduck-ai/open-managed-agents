package sessions

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

func TestWebhookBridgeSkipsDatabaseWithoutNotification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		h      *Handler
		events []db.SessionEvent
	}{
		{name: "no enqueuer", h: &Handler{}, events: []db.SessionEvent{{EventType: "session.status_running"}}},
		{name: "no events", h: &Handler{webhooks: &webhooks.Enqueuer{}}},
		{name: "unmapped events", h: &Handler{webhooks: &webhooks.Enqueuer{}}, events: []db.SessionEvent{
			{EventType: "agent.message"}, {EventType: "agent.thinking"}, {EventType: "span.model_request_start"},
		}},
		{name: "thread identity missing", h: &Handler{webhooks: &webhooks.Enqueuer{}}, events: []db.SessionEvent{
			{EventType: "session.thread_created"}, {EventType: "session.thread_status_idle"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.h.enqueueWebhooksForSessionEvents(t.Context(), "workspace", "session", tc.events)
		})
	}
}

func TestWebhookBridgeCanceledBatchDoesNotQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h := Handler{webhooks: &webhooks.Enqueuer{}}
	h.enqueueWebhooksForSessionEvents(ctx, "workspace", "session", []db.SessionEvent{{EventType: "session.status_running"}})
}

type recordedWebhookEnqueuer struct {
	inputs []webhooks.EnqueueInput
}

func (r *recordedWebhookEnqueuer) Enqueue(_ context.Context, input webhooks.EnqueueInput) {
	r.inputs = append(r.inputs, input)
}

func TestWebhookBridgeUsesPrincipalWithoutDatabaseLookup(t *testing.T) {
	recorder := &recordedWebhookEnqueuer{}
	h := Handler{webhooks: recorder}
	ctx := auth.WithPrincipal(t.Context(), auth.Principal{
		OrganizationUUID:    "org-uuid-1",
		WorkspaceUUID:       "ws-uuid-1",
		WorkspaceExternalID: "ws_ext_1",
	})
	now := time.Now().UTC()
	h.enqueueWebhooksForSessionEvents(ctx, "ws-uuid-1", "sesn_1", []db.SessionEvent{
		{EventType: "session.status_running", CreatedAt: now},
	})
	if len(recorder.inputs) != 1 {
		t.Fatalf("enqueued inputs = %d, want 1", len(recorder.inputs))
	}
	got := recorder.inputs[0]
	if got.OrganizationUUID != "org-uuid-1" || got.WorkspaceExternalID != "ws_ext_1" || got.WorkspaceUUID != "ws-uuid-1" {
		t.Fatalf("unexpected webhook input scope: %+v", got)
	}
}
