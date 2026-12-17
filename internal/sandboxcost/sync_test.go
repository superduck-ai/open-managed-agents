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

type fakeSyncStore struct {
	enabledSince time.Time
	windows      []db.SandboxCostWindow
	writeErr     error
}

func (f *fakeSyncStore) EnsureSandboxCostSyncState(context.Context, time.Time) (db.SandboxCostSyncState, error) {
	return db.SandboxCostSyncState{EnabledSince: f.enabledSince}, nil
}

func (f *fakeSyncStore) ReplaceSandboxCostWindow(_ context.Context, window db.SandboxCostWindow) (db.SandboxCostWindowResult, error) {
	f.windows = append(f.windows, window)
	return db.SandboxCostWindowResult{StartDate: window.StartDate, Inserted: int64(len(window.Days))}, f.writeErr
}

type fakeDailySource struct {
	costs   DailyCosts
	err     error
	windows []TimeWindow
}

func (f *fakeDailySource) CorrectionWindow() time.Duration {
	return testCorrection
}

func (f *fakeDailySource) DailyCosts(_ context.Context, window TimeWindow) (DailyCosts, error) {
	f.windows = append(f.windows, window)
	return f.costs, f.err
}

func dayCost(session string, day int, amount string, provisional bool) SessionDayCost {
	return SessionDayCost{SessionUUID: session, Day: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC), Amount: amount, Currency: "CNY", Provisional: provisional}
}

func newTestSyncer(store *fakeSyncStore, source *fakeDailySource) *Syncer {
	syncer := NewSyncer(store, source, config.SandboxCostConfig{Source: config.SandboxCostSourceE2BRouter, SyncInterval: 15 * time.Minute}, nil)
	syncer.now = func() time.Time { return testNow }
	return syncer
}

func TestSyncFailures(t *testing.T) {
	t.Run("限流转为 snooze", func(t *testing.T) {
		source := &fakeDailySource{err: &RateLimitedError{RetryAfter: 3 * time.Second, Cause: errors.New("429")}}
		store := &fakeSyncStore{enabledSince: testNow.AddDate(0, 0, -30)}
		err := (&syncWorker{syncer: newTestSyncer(store, source)}).Work(context.Background(), &river.Job[syncArgs]{})
		var snooze *river.JobSnoozeError
		if !errors.As(err, &snooze) || snooze.Duration != 3*time.Second || len(store.windows) != 0 {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("其他失败返回错误由 River 重试且不写库", func(t *testing.T) {
		source := &fakeDailySource{err: errors.New("503")}
		store := &fakeSyncStore{enabledSince: testNow.AddDate(0, 0, -30)}
		err := (&syncWorker{syncer: newTestSyncer(store, source)}).Work(context.Background(), &river.Job[syncArgs]{})
		var snooze *river.JobSnoozeError
		if err == nil || errors.As(err, &snooze) || len(store.windows) != 0 {
			t.Fatalf("error = %v windows=%d", err, len(store.windows))
		}
	})
	t.Run("非法金额不写库", func(t *testing.T) {
		source := &fakeDailySource{costs: DailyCosts{Days: []SessionDayCost{dayCost("s", 8, "abc", false)}}}
		store := &fakeSyncStore{enabledSince: testNow.AddDate(0, 0, -30)}
		if err := newTestSyncer(store, source).Sync(context.Background()); err == nil || len(store.windows) != 0 {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("关闭时不调用远端", func(t *testing.T) {
		source := &fakeDailySource{err: errors.New("must not be called")}
		syncer := newTestSyncer(&fakeSyncStore{}, source)
		syncer.cfg.Source = ""
		if err := (&syncWorker{syncer: syncer}).Work(context.Background(), &river.Job[syncArgs]{}); err != nil || len(source.windows) != 0 {
			t.Fatalf("disabled worker ran: %v", err)
		}
	})
}

func TestSyncReplacesWindow(t *testing.T) {
	sessionA := "11111111-1111-4111-8111-111111111111"
	sessionB := "22222222-2222-4222-8222-222222222222"
	source := &fakeDailySource{costs: DailyCosts{Days: []SessionDayCost{
		dayCost(sessionA, 8, "1.000000", false),
		dayCost(sessionA, 8, "0.500000", true),
		dayCost(sessionB, 9, "2.000000", true),
	}, AsOf: testNow}}
	store := &fakeSyncStore{enabledSince: testNow.AddDate(0, 0, -30)}
	if err := newTestSyncer(store, source).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if len(source.windows) != 1 || !source.windows[0].Start.Equal(wantStart) || !source.windows[0].End.Equal(testNow) {
		t.Fatalf("windows = %+v", source.windows)
	}
	window := store.windows[0]
	if !window.StartDate.Equal(wantStart) || !window.EndDate.Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)) || !window.AsOf.Equal(testNow) {
		t.Fatalf("window = %+v", window)
	}
	want := []db.SandboxCostDay{
		{SessionUUID: sessionA, UsageDate: "2026-12-08", Currency: "CNY", Amount: "1.500000", Provisional: true},
		{SessionUUID: sessionB, UsageDate: "2026-12-09", Currency: "CNY", Amount: "2.000000", Provisional: true},
	}
	if len(window.Days) != len(want) || window.Days[0] != want[0] || window.Days[1] != want[1] {
		t.Fatalf("days = %+v", window.Days)
	}
}

func TestSyncWindowStart(t *testing.T) {
	cases := map[string]struct {
		correction   time.Duration
		enabledSince time.Time
		want         time.Time
	}{
		"首次运行从启用日开始":   {correction: testCorrection, enabledSince: testNow.Add(-2 * time.Hour), want: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)},
		"启用较久后只回读修正窗口": {correction: testCorrection, enabledSince: testNow.AddDate(0, -1, 0), want: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		"修正窗口由数据源决定":   {correction: 3 * 24 * time.Hour, enabledSince: testNow.AddDate(0, -1, 0), want: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := syncWindowStart(testNow, tc.correction, tc.enabledSince); !got.Equal(tc.want) {
				t.Fatalf("start = %v", got)
			}
		})
	}
}
