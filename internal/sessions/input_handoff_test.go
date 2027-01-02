package sessions

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
)

type handoffObserver struct {
	observe func(context.Context)
}

func (o handoffObserver) ObserveSessionEvents(ctx context.Context, _ []db.SessionEvent) {
	o.observe(ctx)
}

func TestCommittedSessionInputsSurviveRequestCancellation(t *testing.T) {
	for _, cancelBeforeDelivery := range []bool{true, false} {
		t.Run(map[bool]string{true: "canceled before delivery", false: "canceled during delivery"}[cancelBeforeDelivery], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelBeforeDelivery {
				cancel()
			}
			observed := false
			var observedCtx context.Context
			h := &Handler{
				logger:   slog.New(slog.DiscardHandler),
				eventBus: sessionfanout.NewLocal(),
				eventObserver: handoffObserver{observe: func(deliveryCtx context.Context) {
					cancel()
					observed = true
					observedCtx = deliveryCtx
					if err := deliveryCtx.Err(); err != nil {
						t.Errorf("committed delivery inherited client cancellation: %v", err)
					}
					deadline, ok := deliveryCtx.Deadline()
					if !ok || time.Until(deadline) > time.Minute {
						t.Error("committed delivery must have a deadline within one minute")
					}
				}},
			}
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/events", nil).WithContext(ctx)
			changes := db.SessionEventChanges{Events: []db.SessionEvent{{ExternalID: "committed", SessionExternalID: "session", EventType: "user.message"}}}
			if err := h.deliverSessionInputChanges(response, request, db.Session{}, changes, nil); err != nil {
				t.Fatal(err)
			}
			if observedCtx != nil && !errors.Is(observedCtx.Err(), context.Canceled) {
				t.Errorf("handoff context was not released: %v", observedCtx.Err())
			}
			if !observed || response.Code != http.StatusOK {
				t.Fatalf("observed=%v status=%d", observed, response.Code)
			}
		})
	}
}

func TestCommittedSessionInputReplaySkipsCompletedHandoff(t *testing.T) {
	h := &Handler{}
	changes := db.SessionEventChanges{Replayed: true, InputHandoffCompleted: true, Events: []db.SessionEvent{{EventType: "user.message", ExternalID: "committed"}}}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/events", nil)
	if err := h.deliverSessionInputChanges(response, request, db.Session{}, changes, &db.SessionInputRequest{Key: "same-request"}); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("completed replay status=%d", response.Code)
	}
}

func TestSessionInputHandoffDoesNotRetryAmbiguousDelivery(t *testing.T) {
	unavailable := errors.New("delivery acknowledgement lost after first event")
	for _, replayed := range []bool{false, true} {
		changes := db.SessionEventChanges{Replayed: replayed, Events: []db.SessionEvent{{ExternalID: "first", EventType: "user.message"}, {ExternalID: "second", EventType: "user.message"}}}
		calls := 0
		err := codesessions.QueueSessionInputChangesWith(t.Context(), db.Session{}, changes, func(context.Context, db.Session, []db.SessionEvent, []string) error {
			calls++
			return unavailable
		})
		if !errors.Is(err, unavailable) || calls != 1 {
			t.Fatalf("ambiguous delivery was retried: replayed=%v err=%v calls=%d", replayed, err, calls)
		}
	}
}
