package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestSandboxBinaryText(t *testing.T) {
	for _, size := range []int{1, 20069, 200000} {
		for _, name := range []string{"bash", "read"} {
			data, err := json.Marshal("head\x00" + strings.Repeat("\x00\xff", size) + "尾")
			if err != nil {
				t.Fatal(err)
			}
			raw := []byte(`{"content":[{"type":"text","text":` + string(data) + `}],"structuredContent":{"stdout_truncated":true}}`)
			original := bytes.Clone(raw)
			attachments := &recordingToolSpillAttachments{}
			store := NewFilestoreToolSpillStore(attachments, "workspace", "session", nil)
			result := harnessSandboxResultWithSpill(t.Context(), db.SandboxToolCall{UUID: "call", ToolName: name, State: "succeeded", Result: raw}, store, "session")
			if result.Failed || !utf8.ValidString(result.Text) || strings.ContainsRune(result.Text, 0) || !strings.Contains(result.Text, "head") || len(result.Text) > sessioncontract.HarnessToolResultMaxBytes || !bytes.Equal(original, raw) {
				t.Errorf("%s size %d: unsafe result", name, size)
			}
			for _, body := range attachments.bodies {
				if strings.ContainsRune(body, 0) || !utf8.ValidString(body) {
					t.Error("unsafe spill")
				}
			}
		}
	}
}

func TestSandboxSettlementFailures(t *testing.T) {
	transient := errors.New("temporary outage")
	invalid := fmt.Errorf("settle: %w", &pgconn.PgError{Code: "22021"})
	for _, tc := range []struct {
		name                           string
		age                            time.Duration
		loadErr, writeErr, fallbackErr error
		retry, degraded, ignored       bool
		writes                         int
	}{
		{"storage unavailable", 0, transient, nil, nil, true, false, false, 0},
		{"corrupt object", 0, errToolCallResult, nil, nil, false, true, false, 1},
		{"missing object expired", time.Minute, db.ErrNotFound, nil, nil, false, true, false, 1},
		{"unwritable result", 0, nil, invalid, nil, false, true, false, 2},
		{"temporary db outage", 0, nil, transient, nil, true, false, false, 1},
		{"fallback storage down", time.Minute, nil, transient, transient, true, true, false, 2},
		{"stale tool", 0, nil, db.ErrNotFound, nil, false, false, true, 1},
		{"stale on fallback", 0, nil, invalid, db.ErrNotFound, false, true, true, 2},
		{"budget expired", time.Minute, nil, transient, nil, false, true, false, 2},
		{"late valid result", time.Minute, nil, nil, nil, false, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			got := settleSandboxOutput(t.Context(), time.Now().Add(-tc.age), func(ctx context.Context) (sessioncontract.HarnessToolResult, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("missing deadline")
				}
				return sessioncontract.HarnessToolResult{Text: "original"}, tc.loadErr
			}, func(_ context.Context, result sessioncontract.HarnessToolResult) (db.HarnessToolEventSettlement, error) {
				writes++
				err := tc.writeErr
				if result.Failed {
					if result.Text != sandboxUnavailableResult || len(result.Media) != 0 {
						t.Fatal("unsafe fallback")
					}
					err = tc.fallbackErr
				}
				return db.HarnessToolEventSettlement{Status: db.HarnessToolEventSettled, BatchReady: true}, err
			})
			if got.decision.Retry != tc.retry || got.degraded != tc.degraded || got.ignored != tc.ignored || writes != tc.writes {
				t.Fatalf("writes=%d result=%+v", writes, got)
			}
			if !tc.retry && !tc.ignored && !got.receipt.BatchReady {
				t.Fatal("missing resume")
			}
		})
	}
}

func TestSettlementCancellationAndReplay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	write := func(_ context.Context, _ sessioncontract.HarnessToolResult) (db.HarnessToolEventSettlement, error) {
		calls++
		return db.HarnessToolEventSettlement{Status: db.HarnessToolEventSettled}, nil
	}
	got := settleSandboxOutput(ctx, time.Now().Add(-time.Minute), func(context.Context) (sessioncontract.HarnessToolResult, error) {
		cancel()
		return sessioncontract.HarnessToolResult{}, context.Canceled
	}, write)
	if !got.decision.Retry || calls != 0 {
		t.Fatal("cancelled handler committed a result")
	}
	for i := range 2 {
		result := settleSandboxOutput(t.Context(), time.Now(), func(context.Context) (sessioncontract.HarnessToolResult, error) {
			return sessioncontract.HarnessToolResult{}, errToolCallResult
		}, func(ctx context.Context, r sessioncontract.HarnessToolResult) (db.HarnessToolEventSettlement, error) {
			if calls > 0 {
				return db.HarnessToolEventSettlement{Status: db.HarnessToolEventIgnored}, nil
			}
			return write(ctx, r)
		})
		if result.decision.Retry || calls != 1 || (i == 1 && result.receipt.Status != db.HarnessToolEventIgnored) {
			t.Fatal("invalid replay disposition")
		}
	}
}

func TestSandboxResultText(t *testing.T) {
	if sandboxResultText("a\x00b\xff尾") != "a�b�尾" {
		t.Fatal("invalid text conversion")
	}
	for _, age := range []int{0, 2, 6, 20, 29, 30, 90} {
		want := map[int]int{0: 2, 2: 4, 6: 8, 20: 8, 29: 1, 30: 0, 90: 0}
		if settlementDelay(time.Duration(age)*time.Second) != time.Duration(want[age])*time.Second {
			t.Fatalf("delay at %d", age)
		}
	}
}

func TestSandboxResultProjection(t *testing.T) {
	tool := db.HarnessTool{UUID: "tool", CallID: "toolu_001", Name: "Bash"}
	outcome := newHarnessToolOutcome("thread", tool, sessioncontract.HarnessToolResult{Text: "before\x00after\xff"})
	projected, payload, err := outcome.Project("code")
	if err != nil || projected.Text != "before�after�" || bytes.Contains(payload, []byte(`\u0000`)) || !bytes.Contains(payload, []byte(projected.Text)) {
		t.Fatalf("projection mismatch: %v", err)
	}
}
