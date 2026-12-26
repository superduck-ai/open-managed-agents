package fantasy

import (
	fantasysdk "charm.land/fantasy"
	"context"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestModelRequestTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tokens  int
		phase   string
		elapsed time.Duration
	}{
		{"heartbeats before first token", 0, "first token", 120 * time.Second},
		{"heartbeats after output", 1, "stream idle", 100 * time.Second},
		{"continuous output", 20, "request total", 300 * time.Second},
		{"long success", 5, "", 200 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				provider := &channelStreamModel{streamFn: func(ctx context.Context, _ fantasysdk.Call) fantasysdk.StreamResponse {
					return func(yield func(fantasysdk.StreamPart) bool) {
						for i := 0; ; i++ {
							select {
							case <-ctx.Done():
								return
							case <-time.After(40 * time.Second):
							}
							part := fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeKeepalive}
							if i < tc.tokens {
								part = fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeTextDelta, ID: "0", Delta: "x"}
							}
							if !yield(part) {
								return
							}
							if tc.phase == "" && i+1 == tc.tokens {
								yield(fantasysdk.StreamPart{Type: fantasysdk.StreamPartTypeFinish, FinishReason: fantasysdk.FinishReasonStop})
								return
							}
						}
					}
				}}
				m := NewModel(provider, nil).WithStreamIdleTimeout(60 * time.Second)
				m.firstTokenTimeout = 120 * time.Second
				m.requestTimeout = 300 * time.Second
				completed, err := m.Complete(t.Context(), []harness.Message{harness.UserMessage{Text: "hi"}})
				if time.Since(start) != tc.elapsed {
					t.Fatalf("elapsed=%v err=%v", time.Since(start), err)
				}
				if tc.phase != "" {
					if llm.CodeOf(err) != llm.CodeTimeout || !strings.Contains(err.Error(), tc.phase) {
						t.Fatalf("expected %s timeout, got %v", tc.phase, err)
					}
				} else if err != nil || completed.Message.TextContent("") != "xxxxx" {
					t.Fatalf("completion=%v err=%v", completed, err)
				}
			})
		})
	}
}

func TestModelProgress(t *testing.T) {
	for _, part := range []fantasysdk.StreamPart{{Type: fantasysdk.StreamPartTypeTextDelta}, {Type: fantasysdk.StreamPartTypeKeepalive}} {
		if modelProgress(part) {
			t.Fatalf("unexpected progress: %v", part)
		}
	}
	for _, part := range []fantasysdk.StreamPart{{Type: fantasysdk.StreamPartTypeReasoningDelta, Delta: "x"}, {Type: fantasysdk.StreamPartTypeToolInputStart, ToolCallName: "Read"}, {Type: fantasysdk.StreamPartTypeToolInputDelta, Delta: "{"}} {
		if !modelProgress(part) {
			t.Fatalf("missing progress: %v", part)
		}
	}
}
