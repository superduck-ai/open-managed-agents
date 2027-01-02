package db

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

type forbiddenStorageExecutor struct {
	t *testing.T
}

func (e forbiddenStorageExecutor) Query(_ context.Context, statement yourbatis.Statement, _ yourbatis.BoundSQL) (*sql.Rows, error) {
	e.t.Fatalf("unexpected Query(%s) for zero storage delta", statement.ID)
	return nil, nil
}

func (e forbiddenStorageExecutor) Exec(_ context.Context, statement yourbatis.Statement, _ yourbatis.BoundSQL) (sql.Result, error) {
	e.t.Fatalf("unexpected Exec(%s) for zero storage delta", statement.ID)
	return nil, nil
}

func (forbiddenStorageExecutor) Dialect() yourbatis.Dialect {
	return yourbatis.DialectPostgres
}

func TestApplyWorkspaceStorageDeltaTxSkipsZeroDeltaWithPositiveLimit(t *testing.T) {
	err := applyWorkspaceStorageDeltaTx(
		context.Background(),
		forbiddenStorageExecutor{t: t},
		"22222222-2222-4222-8222-222222222222",
		0,
		0,
		1024,
	)
	if err != nil {
		t.Fatalf("applyWorkspaceStorageDeltaTx(0, 0, 1024) error = %v", err)
	}
}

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
