package compaction_test

import (
	"errors"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

func closedToolStepHistory() []harness.Message {
	return []harness.Message{
		harness.UserMessage{Text: "go"}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "bash",
				Arguments: "{}"},
			)}),

		harness.ToolResult{CallID: "c1", Text: "done"},
	}
}

func TestToolPairingRejectsCorruptAndOutOfBoundsHistory(t *testing.T) {
	orphan := []harness.Message{
		harness.ToolResult{CallID: "orphan", Text: ""},
	}
	if _, err := compaction.ToolPairingBalancedAfter(orphan, 0); !errors.Is(err, compaction.ErrOrphanToolResult) {
		t.Fatalf("orphan rebuild err = %v, want ErrOrphanToolResult", err)
	}

	cache := compaction.NewToolPairingCache()
	safeHead := []harness.Message{harness.UserMessage{Text: "safe head"}}
	if balanced, err := cache.BalancedAfter(0, safeHead, 0); err != nil || !balanced {
		t.Fatalf("safe head BalancedAfter = (%t, %v), want (true, nil)", balanced, err)
	}
	appendedOrphan := append(safeHead, harness.ToolResult{CallID: "orphan"})
	if _, err := cache.BalancedAfter(0, appendedOrphan, 1); !errors.Is(err, compaction.ErrOrphanToolResult) {
		t.Fatalf("first orphan tail err = %v, want ErrOrphanToolResult", err)
	}
	if _, err := cache.BalancedAfter(0, appendedOrphan, 1); !errors.Is(err, compaction.ErrOrphanToolResult) {
		t.Fatalf("repeated orphan tail err = %v, want ErrOrphanToolResult", err)
	}

	if _, err := compaction.ToolPairingBalancedBefore(nil, 0); !errors.Is(err, compaction.ErrSurfaceNotFound) {
		t.Fatalf("empty surface before err = %v, want ErrSurfaceNotFound", err)
	}
	if _, err := compaction.ToolPairingBalancedAfter(nil, 0); !errors.Is(err, compaction.ErrSurfaceNotFound) {
		t.Fatalf("empty surface after err = %v, want ErrSurfaceNotFound", err)
	}
	closed := closedToolStepHistory()
	if _, err := compaction.ToolPairingBalancedBefore(closed, -1); !errors.Is(err, compaction.ErrSurfaceNotFound) {
		t.Fatalf("negative index err = %v, want ErrSurfaceNotFound", err)
	}
	if _, err := compaction.ToolPairingBalancedAfter(closed, 99); !errors.Is(err, compaction.ErrSurfaceNotFound) {
		t.Fatalf("out-of-range index err = %v, want ErrSurfaceNotFound", err)
	}
}

func TestToolPairingClassifiesClosedOpenAndMultiCallSteps(t *testing.T) {
	closed := closedToolStepHistory()
	wantBefore := []bool{true, true, false}
	wantAfter := []bool{true, false, true}
	for i := range closed {
		gotBefore, err := compaction.ToolPairingBalancedBefore(closed, i)
		if err != nil || gotBefore != wantBefore[i] {
			t.Fatalf("before[%d] = (%t, %v), want (%t, nil)", i, gotBefore, err, wantBefore[i])
		}
		gotAfter, err := compaction.ToolPairingBalancedAfter(closed, i)
		if err != nil || gotAfter != wantAfter[i] {
			t.Fatalf("after[%d] = (%t, %v), want (%t, nil)", i, gotAfter, err, wantAfter[i])
		}
	}

	open := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "open", Name: "bash",
			Arguments: "{}",
		})}),
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(open, 0); err != nil || balanced {
		t.Fatalf("open single call after = (%t, %v), want (false, nil)", balanced, err)
	}

	multi := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "one",
			Arguments: "{}"}),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c2", Name: "two",
			Arguments: "{}",
		})}),

		harness.ToolResult{CallID: "c1"},
		harness.ToolResult{CallID: "c2"},
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(multi, 1); err != nil || balanced {
		t.Fatalf("multi-call after first result = (%t, %v), want (false, nil)", balanced, err)
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(multi, 2); err != nil || !balanced {
		t.Fatalf("multi-call after second result = (%t, %v), want (true, nil)", balanced, err)
	}

	midStep := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "bash",
			Arguments: "{}"},
		)}),

		harness.UserMessage{Text: "background update"},
		harness.ToolResult{CallID: "c1"},
	}
	if balanced, err := compaction.ToolPairingBalancedBefore(midStep, 1); err != nil || balanced {
		t.Fatalf("neutral mid-step before = (%t, %v), want (false, nil)", balanced, err)
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(midStep, 1); err != nil || balanced {
		t.Fatalf("neutral mid-step after = (%t, %v), want (false, nil)", balanced, err)
	}

	free := []harness.Message{harness.UserMessage{Text: "idle injection"}}
	if balanced, err := compaction.ToolPairingBalancedBefore(free, 0); err != nil || !balanced {
		t.Fatalf("free node before = (%t, %v), want (true, nil)", balanced, err)
	}
	if balanced, err := compaction.ToolPairingBalancedAfter(free, 0); err != nil || !balanced {
		t.Fatalf("free node after = (%t, %v), want (true, nil)", balanced, err)
	}
}

func TestToolPairingCacheRefreshesOnAppendReplaceAndShrink(t *testing.T) {
	cache := compaction.NewToolPairingCache()
	history := closedToolStepHistory()
	if balanced, err := cache.BalancedAfter(0, history, 2); err != nil || !balanced {
		t.Fatalf("initial balanced after = (%t, %v)", balanced, err)
	}
	if balanced, err := cache.BalancedBefore(0, history, 0); err != nil || !balanced {
		t.Fatalf("cached balanced before = (%t, %v)", balanced, err)
	}
	if balanced, err := cache.BalancedAfter(0, history, 1); err != nil || balanced {
		t.Fatalf("cached assistant after = (%t, %v), want false", balanced, err)
	}

	history = append(history,
		harness.UserMessage{Text: "tail"}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c2", Name: "two",
				Arguments: "{}"}),
		}),

		harness.ToolResult{CallID: "c2"},
	)
	if balanced, err := cache.BalancedAfter(0, history, 5); err != nil || !balanced {
		t.Fatalf("appended balanced after = (%t, %v)", balanced, err)
	}

	replaced := []harness.Message{compaction.CheckpointMessage("summary", "cmp_1", "")}
	if balanced, err := cache.BalancedBefore(1, replaced, 0); err != nil || !balanced {
		t.Fatalf("replaced checkpoint before = (%t, %v)", balanced, err)
	}
	if balanced, err := cache.BalancedAfter(1, replaced, 0); err != nil || !balanced {
		t.Fatalf("replaced checkpoint after = (%t, %v)", balanced, err)
	}
	if _, err := cache.BalancedAfter(1, replaced, 2); !errors.Is(err, compaction.ErrSurfaceNotFound) {
		t.Fatalf("stale index after replace err = %v, want ErrSurfaceNotFound", err)
	}

	regressed := []harness.Message{harness.UserMessage{Text: "a"}, harness.UserMessage{Text: "b"}}
	if balanced, err := cache.BalancedAfter(2, regressed, 1); err != nil || !balanced {
		t.Fatalf("before shrink = (%t, %v)", balanced, err)
	}
	if balanced, err := cache.BalancedAfter(2, regressed[:1], 0); err != nil || !balanced {
		t.Fatalf("defensive shrink rebuild = (%t, %v)", balanced, err)
	}
}
