package sandboxcost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeStore struct {
	state     db.SandboxCostSyncState
	snapshots []db.SandboxCostSnapshot
	err       error
}

func (f *fakeStore) SandboxCostSyncState(context.Context) (db.SandboxCostSyncState, error) {
	return f.state, nil
}

func (f *fakeStore) ApplySandboxCostSnapshot(_ context.Context, snapshot db.SandboxCostSnapshot) (db.SandboxCostChanges, error) {
	f.snapshots = append(f.snapshots, snapshot)
	return db.SandboxCostChanges{}, f.err
}

type fakeSource struct {
	costs  DailyCosts
	err    error
	starts []time.Time
}

func (f *fakeSource) DailyCosts(_ context.Context, start, _ time.Time) (DailyCosts, error) {
	f.starts = append(f.starts, start)
	return f.costs, f.err
}

func newTestSyncer(store *fakeStore, source *fakeSource) *Syncer {
	syncer := NewSyncer(store, source, config.SandboxCostConfig{APIURL: "https://router.example.test", APIKey: "key", LateDays: 7, SyncInterval: time.Minute}, nil)
	syncer.now = func() time.Time { return testNow }
	return syncer
}

func TestSyncFailures(t *testing.T) {
	t.Run("数据源失败时不写库", func(t *testing.T) {
		store := &fakeStore{}
		if err := newTestSyncer(store, &fakeSource{err: errors.New("503")}).Sync(context.Background()); err == nil || len(store.snapshots) != 0 {
			t.Fatalf("error = %v snapshots = %d", err, len(store.snapshots))
		}
	})
	t.Run("写库失败时返回错误", func(t *testing.T) {
		if err := newTestSyncer(&fakeStore{err: errors.New("db")}, &fakeSource{}).Sync(context.Background()); err == nil {
			t.Fatal("write failure ignored")
		}
	})
	t.Run("关闭时不调用数据源", func(t *testing.T) {
		source := &fakeSource{}
		syncer := newTestSyncer(&fakeStore{}, source)
		syncer.cfg.APIURL = ""
		if err := (&syncWorker{syncer: syncer}).Work(context.Background(), &river.Job[syncArgs]{}); err != nil || len(source.starts) != 0 {
			t.Fatalf("error = %v calls = %d", err, len(source.starts))
		}
	})
}

func TestSyncWindows(t *testing.T) {
	ago := func(age time.Duration) *time.Time { return new(testNow.Add(-age)) }
	date := func(year int, month time.Month, dayOfMonth int) time.Time {
		return time.Date(year, month, dayOfMonth, 0, 0, 0, 0, time.UTC)
	}
	cases := map[string]struct {
		lastFull *time.Time
		start    time.Time
		full     bool
	}{
		"首次运行读取整个修正窗口":    {start: date(2026, 12, 1), full: true},
		"一小时内只刷新昨天和今天":    {lastFull: ago(59 * time.Minute), start: date(2026, 12, 8)},
		"满一小时重读修正窗口":      {lastFull: ago(time.Hour), start: date(2026, 12, 1), full: true},
		"停机后从上次全量同步往前补":   {lastFull: ago(20 * day), start: date(2026, 11, 11), full: true},
		"补数不超过数据源允许的最大跨度": {lastFull: ago(500 * day), start: date(2025, 12, 9), full: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{state: db.SandboxCostSyncState{LastFullSyncAt: tc.lastFull}}
			source := &fakeSource{costs: DailyCosts{AsOf: testNow, Days: []db.SandboxCostDay{{SessionUUID: testSession}}}}
			if err := newTestSyncer(store, source).Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := store.snapshots[0]
			if !source.starts[0].Equal(tc.start) || !got.Start.Equal(tc.start) || (got.FullSyncAt != nil) != tc.full || !got.AsOf.Equal(testNow) || len(got.Days) != 1 {
				t.Fatalf("start = %v snapshot = %+v", source.starts[0], got)
			}
		})
	}
}
