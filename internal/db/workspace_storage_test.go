package db

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAddWorkspaceStorageDelta(t *testing.T) {
	t.Run("rejects underflow and overflow", func(t *testing.T) {
		for _, testCase := range []struct {
			name    string
			current int64
			delta   int64
			wantErr error
		}{
			{name: "underflow", current: 2, delta: -3, wantErr: ErrStorageUsageUnderflow},
			{name: "minimum delta", current: math.MaxInt64, delta: math.MinInt64, wantErr: ErrStorageUsageUnderflow},
			{name: "overflow", current: math.MaxInt64, delta: 1, wantErr: ErrStorageLimitExceeded},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				_, err := addWorkspaceStorageDelta(testCase.current, testCase.delta)
				if err == nil {
					t.Fatal("addWorkspaceStorageDelta() error = nil")
				}
				if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
					t.Fatalf("addWorkspaceStorageDelta() error = %v, want %v", err, testCase.wantErr)
				}
			})
		}
	})

	t.Run("applies positive zero and negative deltas", func(t *testing.T) {
		for _, testCase := range []struct {
			current int64
			delta   int64
			want    int64
		}{
			{current: 2, delta: 3, want: 5},
			{current: 2, delta: 0, want: 2},
			{current: 5, delta: -3, want: 2},
		} {
			got, err := addWorkspaceStorageDelta(testCase.current, testCase.delta)
			if err != nil {
				t.Fatalf("addWorkspaceStorageDelta(%d, %d): %v", testCase.current, testCase.delta, err)
			}
			if got != testCase.want {
				t.Fatalf("addWorkspaceStorageDelta(%d, %d) = %d, want %d", testCase.current, testCase.delta, got, testCase.want)
			}
		}
	})
}

func TestWorkspaceStorageGate(t *testing.T) {
	t.Run("caps concurrency per workspace and allows parallel workspaces", func(t *testing.T) {
		var gate workspaceStorageGate
		const limit = 2
		const callers = 6

		var activeSame atomic.Int32
		var maxSame atomic.Int32
		var wg sync.WaitGroup
		release := make(chan struct{})
		entered := make(chan struct{}, limit)

		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := gate.runWithLimit(context.Background(), "ws-a", limit, func() error {
					cur := activeSame.Add(1)
					for {
						prev := maxSame.Load()
						if cur <= prev || maxSame.CompareAndSwap(prev, cur) {
							break
						}
					}
					select {
					case entered <- struct{}{}:
					default:
					}
					<-release
					activeSame.Add(-1)
					return nil
				})
				if err != nil {
					t.Errorf("gate.runWithLimit(ws-a) = %v", err)
				}
			}()
		}

		for range limit {
			<-entered
		}

		otherErr := gate.runWithLimit(context.Background(), "ws-b", limit, func() error {
			return nil
		})
		if otherErr != nil {
			t.Fatalf("gate.runWithLimit(ws-b) = %v", otherErr)
		}

		close(release)
		wg.Wait()

		if got := maxSame.Load(); got > limit {
			t.Fatalf("max concurrent callers for ws-a = %d, want <= %d", got, limit)
		}
		gate.mu.Lock()
		remaining := len(gate.entries)
		gate.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("remaining gate entries = %d, want 0", remaining)
		}
	})

	t.Run("respects context cancellation while queued and cleans up", func(t *testing.T) {
		var gate workspaceStorageGate
		holding := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- gate.runWithLimit(context.Background(), "ws-cancel", 1, func() error {
				close(holding)
				<-release
				return nil
			})
		}()

		<-holding
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		err := gate.runWithLimit(ctx, "ws-cancel", 1, func() error {
			t.Fatal("queued callback ran after context cancellation")
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued error = %v, want context.DeadlineExceeded", err)
		}

		close(release)
		if err := <-done; err != nil {
			t.Fatalf("holder error = %v", err)
		}

		gate.mu.Lock()
		remaining := len(gate.entries)
		gate.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("remaining gate entries = %d, want 0", remaining)
		}
	})
}
