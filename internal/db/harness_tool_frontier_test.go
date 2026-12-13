package db

import (
	"slices"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestSelectFrontierPromotions(t *testing.T) {
	done := "ok"
	cases := []struct {
		name        string
		batch       []harnessToolRow
		maxParallel int
		want        []int
	}{
		{
			name: "parallel prefix stops at exclusive barrier",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        []int{0, 1},
		},
		{
			name: "exclusive barrier waits until all earlier parallel calls finish",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchCompleted, Result: &done},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchDispatched},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        nil,
		},
		{
			name: "exclusive barrier promotes alone after parallel wave completes",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchCompleted, Result: &done},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchCompleted, Result: &done},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        []int{2},
		},
		{
			name: "parallel wave unlocks after exclusive barrier finishes even if failed",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchCompleted, Result: &done, Failed: true},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        []int{1, 2},
		},
		{
			name: "rolling pool caps concurrency and replenishes one slot",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchDispatched},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchCompleted, Result: &done},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchQueued},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 3,
			want:        []int{3},
		},
		{
			name: "pending approval blocks frontier",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchPendingApproval},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        nil,
		},
		{
			name: "denied tool does not block subsequent calls",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchPendingApproval, Decision: "deny"},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        []int{1},
		},
		{
			name: "staged tool interrupts as aborted before dispatch",
			batch: []harnessToolRow{
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: false, DispatchState: HarnessToolDispatchDispatched},
				{Pool: sessioncontract.HarnessToolPoolSandbox, ConcurrencySafe: true, DispatchState: HarnessToolDispatchStaged},
			},
			maxParallel: 10,
			want:        nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := selectFrontierPromotions(tc.batch, tc.maxParallel)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("selectFrontierPromotions() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStagedToolInterruptRecoveryClassification(t *testing.T) {
	staged := harnessToolRow{Pool: sessioncontract.HarnessToolPoolSandbox, DispatchState: HarnessToolDispatchStaged}
	if harnessToolWasDispatched(staged) {
		t.Fatal("staged tool should not be treated as dispatched")
	}
	if got := harnessInterruptedToolHistoryText(staged, true); got != harness.ToolAbortedBeforeDispatchText {
		t.Fatalf("staged user-cancel text = %q, want %q", got, harness.ToolAbortedBeforeDispatchText)
	}
}
