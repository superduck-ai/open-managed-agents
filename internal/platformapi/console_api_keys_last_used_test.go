package platformapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

type stubKeyLastUsedStore struct {
	values map[string]time.Time
	err    error
}

func (s stubKeyLastUsedStore) TouchAPIKey(context.Context, string, time.Time)         {}
func (s stubKeyLastUsedStore) TouchEnvironmentKey(context.Context, string, time.Time) {}
func (s stubKeyLastUsedStore) GetAPIKeysLastUsed(context.Context, []string) (map[string]time.Time, error) {
	return s.values, s.err
}

func TestMergeConsoleAPIKeysLastUsed(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	older := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	keys := []ConsoleAPIKey{
		{ID: "k1", WorkspaceAPIKeyUUID: "u1", LastUsedAt: nil},
		{ID: "k2", WorkspaceAPIKeyUUID: "u2", LastUsedAt: &older},
		{ID: "k3", WorkspaceAPIKeyUUID: "u3", LastUsedAt: &newer},
	}
	store := stubKeyLastUsedStore{values: map[string]time.Time{
		"u1": newer,
		"u2": newer,
		"u3": older,
	}}
	mergeConsoleAPIKeysLastUsed(t.Context(), keys, store, logger)

	if keys[0].LastUsedAt == nil || !keys[0].LastUsedAt.Equal(newer) {
		t.Fatalf("k1 last_used_at = %v, want %v", keys[0].LastUsedAt, newer)
	}
	if keys[1].LastUsedAt == nil || !keys[1].LastUsedAt.Equal(newer) {
		t.Fatalf("k2 last_used_at = %v, want %v", keys[1].LastUsedAt, newer)
	}
	if keys[2].LastUsedAt == nil || !keys[2].LastUsedAt.Equal(newer) {
		t.Fatalf("k3 last_used_at = %v, want DB newer %v", keys[2].LastUsedAt, newer)
	}

	keysErr := []ConsoleAPIKey{{ID: "k1", WorkspaceAPIKeyUUID: "u1", LastUsedAt: &older}}
	mergeConsoleAPIKeysLastUsed(t.Context(), keysErr, stubKeyLastUsedStore{err: errors.New("redis down")}, logger)
	if keysErr[0].LastUsedAt == nil || !keysErr[0].LastUsedAt.Equal(older) {
		t.Fatalf("expected DB fallback on redis error, got %v", keysErr[0].LastUsedAt)
	}
}
