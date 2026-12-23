package harnessworker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestDeferredHistoryWarmup(t *testing.T) {
	for _, tc := range []struct {
		free int32
		warm bool
	}{{0, false}, {1, false}, {2, true}} {
		t.Run(fmt.Sprint(tc.free), func(t *testing.T) {
			cache := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
			session := uuid.NewString()
			thread := cloudharness.ThreadID(session)
			store := &fakeHistoryStore{exists: true}
			if _, err := cache.Load(t.Context(), store, session, thread, store.watermark()); err != nil {
				t.Fatal(err)
			}
			store.appendText("first", cloudharness.NewUserMessage("first", nil))
			store.resetCounters()
			cache.warmCommitted(t.Context(), store, session, thread, 0, tc.free)
			if (store.rangeCalls != 0) != tc.warm {
				t.Fatalf("range calls = %d", store.rangeCalls)
			}
			history, err := cache.Load(t.Context(), store, session, thread, store.watermark())
			if err != nil || len(history.Messages) != 1 || store.rangeCalls != 1 {
				t.Fatalf("messages=%d reads=%d err=%v", len(history.Messages), store.rangeCalls, err)
			}
			present, err := history.HasMessageID(t.Context(), store, thread, "first")
			if err != nil || !present {
				t.Fatalf("present=%v err=%v", present, err)
			}
		})
	}
}

func TestHeartbeatPhases(t *testing.T) {
	if firstHeartbeatDelay("") != heartbeatPeriod {
		t.Fatal("empty turn changed default cadence")
	}
	buckets := map[time.Duration]int{}
	for i := range 51 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i)
		d := firstHeartbeatDelay(id)
		if d < 2*time.Second || d > heartbeatPeriod || d != firstHeartbeatDelay(id) {
			t.Fatalf("invalid delay %v", d)
		}
		buckets[d/(500*time.Millisecond)]++
	}
	if len(buckets) < 5 {
		t.Fatalf("clustered first beats %v", buckets)
	}
}

func TestSpanUsesScopedPrimary(t *testing.T) {
	w := &Worker{spanPrimary: func(ctx context.Context, workspace, session, id string) string {
		if workspace != "ws" || session != "uuid" || id != "session" {
			t.Fatal(workspace, session, id)
		}
		return "primary"
	}}
	claim := db.HarnessTurnClaim{Subagent: &db.SessionThread{ExternalID: "child"}}
	scope := w.workerSpanScope(t.Context(), claim, db.Session{WorkspaceUUID: "ws", UUID: "uuid", ExternalID: "session"})
	if scope.PrimaryThreadID != "primary" || scope.ThreadID != "child" {
		t.Fatal(scope)
	}
}
