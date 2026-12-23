package harnessworker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	basic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
)

func TestCompactionPressureCooldown(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	calls := 0
	engine := func() *basic.Engine {
		cache := newPressureFailureCache()
		cache.shared = client
		e, err := basic.NewEngine(basic.Options{
			Config:           basic.Config{PolicyConfig: basic.PolicyConfig{HeadroomTokens: new(0), MaxTokens: new(64), RetainTokens: new(1)}},
			PressureCooldown: cache.check,
			Summarizer: basic.SummarizerFunc(func(context.Context, basic.SummarizationInput) (basic.SummaryResult, error) {
				calls++
				return basic.SummaryResult{}, basic.ErrTruncatedSummary
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	req := basic.CompactRequest{ThreadID: "thread", Target: basic.ModelTarget{Provider: "p", Model: "m"}, ContextWindow: 1000,
		History: []cloudharness.Message{cloudharness.UserMessage{Text: strings.Repeat("long ", 1000)}, cloudharness.TextAssistantMessage("tail")}}
	attempt := func(trigger compaction.CompactionTrigger, want int, failure bool) {
		t.Helper()
		res, _, err := engine().CompactIfNeeded(t.Context(), req, trigger)
		if res != nil || calls != want || failure && !errors.Is(err, basic.ErrTruncatedSummary) || !failure && err != nil {
			t.Fatalf("calls %d, expected %d, result %v error %v", calls, want, res, err)
		}
	}
	attempt(compaction.TriggerPressure, 1, true)
	req.History[1] = cloudharness.TextAssistantMessage("new tail")
	attempt(compaction.TriggerPressure, 1, false)
	attempt(compaction.TriggerContextOverflow, 2, true)
	if _, err := engine().CompactNow(t.Context(), req, "manual"); !errors.Is(err, basic.ErrTruncatedSummary) || calls != 3 {
		t.Fatalf("manual: %v calls %d", err, calls)
	}
	mr.FastForward(pressureFailureTTL)
	attempt(compaction.TriggerPressure, 4, true)
	req.ThreadID = "another"
	attempt(compaction.TriggerPressure, 5, true)
	req.History[0] = cloudharness.UserMessage{Text: strings.Repeat("diff ", 1000)}
	attempt(compaction.TriggerPressure, 6, true)
}
