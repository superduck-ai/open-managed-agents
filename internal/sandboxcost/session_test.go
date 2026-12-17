package sandboxcost

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var (
	testNow     = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	testSession = db.Session{UUID: "33333333-3333-4333-8333-333333333333", ExternalID: "sesn_1", OrganizationUUID: "org", WorkspaceUUID: "ws"}
)

type fakeSessionStore struct {
	mu          sync.Mutex
	stateFound  bool
	sandboxes   []db.SessionSandboxCost
	listErr     error
	listCalls   int
	recorded    []db.SandboxCostObservation
	createdFrom time.Time
	queried     [][]string
}

func (f *fakeSessionStore) FindSandboxCostSyncState(context.Context) (db.SandboxCostSyncState, bool, error) {
	return db.SandboxCostSyncState{EnabledSince: testNow.Add(-time.Hour)}, f.stateFound, nil
}

func (f *fakeSessionStore) ListSessionSandboxCosts(_ context.Context, query db.SessionSandboxCostQuery) ([]db.SessionSandboxCost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.createdFrom = query.CreatedSince
	f.queried = append(f.queried, query.SessionUUIDs)
	if f.listErr != nil {
		return nil, f.listErr
	}
	var rows []db.SessionSandboxCost
	for _, sandbox := range f.sandboxes {
		if sandbox.SessionUUID == "" {
			sandbox.SessionUUID = testSession.UUID
		}
		if slices.Contains(query.SessionUUIDs, sandbox.SessionUUID) {
			rows = append(rows, sandbox)
		}
	}
	return rows, nil
}

func (f *fakeSessionStore) RecordSandboxCostObservation(_ context.Context, cost db.SandboxCostObservation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded = append(f.recorded, cost)
	for index := range f.sandboxes {
		if f.sandboxes[index].SandboxUUID == cost.SandboxUUID {
			current := &f.sandboxes[index]
			stableAfter := cost.StableAfter
			if current.Observed {
				stableAfter = current.StableAfter
			}
			*current = db.SessionSandboxCost{SessionUUID: current.SessionUUID, SandboxUUID: cost.SandboxUUID, ProviderSandboxID: current.ProviderSandboxID, Observed: true, Amount: cost.Amount, Currency: cost.Currency, AsOf: cost.AsOf, StableAfter: stableAfter}
		}
	}
	return nil
}

type fakeCostReader struct {
	mu      sync.Mutex
	items   []CurrentCostObservation
	missing []string
	err     error
	delay   time.Duration
	calls   int
	lastID  []string
}

func (f *fakeCostReader) CurrentCosts(ctx context.Context, ids []string) (CurrentCosts, error) {
	f.mu.Lock()
	f.calls++
	f.lastID = ids
	items, missing, err, delay := f.items, f.missing, f.err, f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return CurrentCosts{}, ctx.Err()
		}
	}
	return CurrentCosts{Observations: items, Missing: missing}, err
}

func (f *fakeCostReader) set(items ...CurrentCostObservation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = items
}

func sandboxCost(id, amount, currency string, final bool) CurrentCostObservation {
	item := CurrentCostObservation{ExternalID: id, Amount: amount, Currency: currency, Provisional: !final, AsOf: testNow}
	if final {
		item.StableAfter = testNow.Add(testCorrection)
	}
	return item
}

const testCorrection = 8 * 24 * time.Hour

func withCurrency(sandbox db.SessionSandboxCost, currency string) db.SessionSandboxCost {
	sandbox.Currency = currency
	return sandbox
}

func frozenSandbox(session, sandboxUUID, providerID, amount string) db.SessionSandboxCost {
	return db.SessionSandboxCost{SessionUUID: session, SandboxUUID: sandboxUUID, ProviderSandboxID: providerID, Observed: true, Amount: amount, Currency: "CNY", AsOf: testNow.Add(-9 * 24 * time.Hour), StableAfter: testNow.Add(-time.Hour)}
}

func newTestSessionCosts(store *fakeSessionStore, reader *fakeCostReader) (*SessionCosts, *time.Time) {
	now := testNow
	costs := NewSessionCosts(store, reader, config.SandboxCostConfig{RequestTimeout: 50 * time.Millisecond, CacheTTL: 30 * time.Second}, nil)
	costs.now = func() time.Time { return now }
	return costs, &now
}

func TestSessionCostFailures(t *testing.T) {
	t.Run("同步状态未初始化时省略", func(t *testing.T) {
		store := &fakeSessionStore{sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		costs, _ := newTestSessionCosts(store, &fakeCostReader{})
		if _, found := costs.SessionCost(context.Background(), testSession); found || store.listCalls != 0 {
			t.Fatal("cost returned before sync state exists")
		}
	})
	t.Run("没有沙箱时省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true}
		reader := &fakeCostReader{}
		costs, _ := newTestSessionCosts(store, reader)
		if _, found := costs.SessionCost(context.Background(), testSession); found || reader.calls != 0 {
			t.Fatal("cost returned without sandboxes")
		}
		if !store.createdFrom.Equal(testNow.Add(-time.Hour)) {
			t.Fatalf("created since = %v", store.createdFrom)
		}
	})
	t.Run("远端失败且无缓存时省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		costs, _ := newTestSessionCosts(store, &fakeCostReader{err: errors.New("503")})
		if _, found := costs.SessionCost(context.Background(), testSession); found {
			t.Fatal("cost returned on failure")
		}
	})
	t.Run("数据库失败时省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, listErr: errors.New("db down")}
		costs, _ := newTestSessionCosts(store, &fakeCostReader{})
		if _, found := costs.SessionCost(context.Background(), testSession); found {
			t.Fatal("cost returned on db failure")
		}
	})
	t.Run("超时在 request_timeout 内返回最近已知值", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "1.000000", "CNY", false)}}
		costs, now := newTestSessionCosts(store, reader)
		if first, found := costs.SessionCost(context.Background(), testSession); !found || first.Amount != "1.000000" {
			t.Fatalf("first = %+v %v", first, found)
		}
		*now = now.Add(time.Minute)
		reader.mu.Lock()
		reader.delay = 5 * time.Second
		reader.mu.Unlock()
		started := time.Now()
		stale, found := costs.SessionCost(context.Background(), testSession)
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("slow fallback: %v", elapsed)
		}
		if !found || stale.Amount != "1.000000" || !stale.Provisional {
			t.Fatalf("stale = %+v %v", stale, found)
		}
	})
	t.Run("多币种时省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{
			withCurrency(frozenSandbox("", "a", "sbx_a", "1.000000"), "USD"),
			{SandboxUUID: "b", ProviderSandboxID: "sbx_b"},
		}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_b", "2.000000", "CNY", false)}}
		costs, _ := newTestSessionCosts(store, reader)
		if _, found := costs.SessionCost(context.Background(), testSession); found {
			t.Fatal("mixed currencies returned")
		}
	})
}

func TestSessionCostSuccess(t *testing.T) {
	t.Run("求和、provisional 与 TTL 缓存", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{
			frozenSandbox("", "a", "sbx_a", "1.100000"),
			{SandboxUUID: "b", ProviderSandboxID: "sbx_b"},
		}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_b", "0.250000", "CNY", false)}}
		costs, now := newTestSessionCosts(store, reader)
		got, found := costs.SessionCost(context.Background(), testSession)
		want := Amount{Amount: "1.350000", Currency: "CNY", Provisional: true, AsOf: testNow}
		if !found || got != want {
			t.Fatalf("cost = %+v %v", got, found)
		}
		if len(reader.lastID) != 1 || reader.lastID[0] != "sbx_b" {
			t.Fatalf("queried ids = %v", reader.lastID)
		}
		*now = now.Add(10 * time.Second)
		costs.SessionCost(context.Background(), testSession)
		if reader.calls != 1 || store.listCalls != 1 {
			t.Fatalf("cache miss within ttl: calls=%d list=%d", reader.calls, store.listCalls)
		}
		*now = now.Add(time.Minute)
		costs.SessionCost(context.Background(), testSession)
		if reader.calls != 2 {
			t.Fatalf("cache not refreshed after ttl: %d", reader.calls)
		}
	})
	t.Run("final 后在迟到修正窗口内继续重读并更新本地值", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "3.000000", "CNY", true)}}
		costs, now := newTestSessionCosts(store, reader)
		first, found := costs.SessionCost(context.Background(), testSession)
		if !found || first.Provisional || first.Amount != "3.000000" {
			t.Fatalf("first = %+v", first)
		}
		if len(store.recorded) != 1 || store.recorded[0].SandboxUUID != "a" || store.recorded[0].WorkspaceUUID != "ws" || !store.recorded[0].StableAfter.Equal(testNow.Add(testCorrection)) {
			t.Fatalf("recorded = %+v", store.recorded)
		}
		*now = now.Add(3 * 24 * time.Hour)
		corrected := sandboxCost("sbx_a", "3.400000", "CNY", true)
		corrected.AsOf = *now
		corrected.StableAfter = now.Add(testCorrection)
		reader.set(corrected)
		second, found := costs.SessionCost(context.Background(), testSession)
		if !found || second.Amount != "3.400000" || reader.calls != 2 || len(store.recorded) != 2 {
			t.Fatalf("second = %+v calls=%d recorded=%d", second, reader.calls, len(store.recorded))
		}
		if store.sandboxes[0].Amount != "3.400000" || !store.sandboxes[0].StableAfter.Equal(testNow.Add(testCorrection)) {
			t.Fatalf("stored = %+v", store.sandboxes[0])
		}
	})
	t.Run("超过迟到修正窗口后复用本地值不再请求", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "3.000000", "CNY", true)}}
		costs, now := newTestSessionCosts(store, reader)
		costs.SessionCost(context.Background(), testSession)
		*now = testNow.Add(testCorrection)
		reader.set(sandboxCost("sbx_a", "9.000000", "CNY", true))
		got, found := costs.SessionCost(context.Background(), testSession)
		if !found || got.Amount != "3.000000" || got.Provisional || reader.calls != 1 {
			t.Fatalf("got = %+v calls=%d", got, reader.calls)
		}
	})
	t.Run("远端找不到的沙箱不当 0 并标为 provisional", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{
			{SandboxUUID: "a", ProviderSandboxID: "sbx_a"},
			{SandboxUUID: "b", ProviderSandboxID: "sbx_b"},
		}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "1.000000", "CNY", true)}, missing: []string{"sbx_b"}}
		costs, _ := newTestSessionCosts(store, reader)
		got, found := costs.SessionCost(context.Background(), testSession)
		if !found || got.Amount != "1.000000" || !got.Provisional {
			t.Fatalf("got = %+v %v", got, found)
		}
	})
	t.Run("全部沙箱都找不到时省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		costs, _ := newTestSessionCosts(store, &fakeCostReader{missing: []string{"sbx_a"}})
		if got, found := costs.SessionCost(context.Background(), testSession); found {
			t.Fatalf("got = %+v", got)
		}
	})
	t.Run("并发请求合并为一次远端调用", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: []db.SessionSandboxCost{{SandboxUUID: "a", ProviderSandboxID: "sbx_a"}}}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "1.000000", "CNY", false)}, delay: 20 * time.Millisecond}
		costs, _ := newTestSessionCosts(store, reader)
		var group sync.WaitGroup
		for range 8 {
			group.Go(func() { costs.SessionCost(context.Background(), testSession) })
		}
		group.Wait()
		if reader.calls != 1 {
			t.Fatalf("calls = %d", reader.calls)
		}
	})
}

func TestSessionCostCacheEviction(t *testing.T) {
	costs, _ := newTestSessionCosts(&fakeSessionStore{}, &fakeCostReader{})
	costs.maxEntries = 4
	for index := range 10 {
		costs.remember(string(rune('a'+index)), cacheEntry{expiresAt: testNow.Add(time.Minute)})
	}
	if len(costs.entries) > costs.maxEntries {
		t.Fatalf("cache grew to %d", len(costs.entries))
	}
}

var (
	pageSessionB = db.Session{UUID: "44444444-4444-4444-8444-444444444444", ExternalID: "sesn_2", OrganizationUUID: "org", WorkspaceUUID: "ws"}
	pageSessionC = db.Session{UUID: "55555555-5555-4555-8555-555555555555", ExternalID: "sesn_3", OrganizationUUID: "org", WorkspaceUUID: "ws"}
	pageSessions = []db.Session{testSession, pageSessionB, pageSessionC}
)

func pageSandboxes() []db.SessionSandboxCost {
	return []db.SessionSandboxCost{
		{SessionUUID: testSession.UUID, SandboxUUID: "a", ProviderSandboxID: "sbx_a"},
		frozenSandbox(pageSessionB.UUID, "b", "sbx_b", "2.000000"),
		{SessionUUID: pageSessionC.UUID, SandboxUUID: "c", ProviderSandboxID: "sbx_c"},
	}
}

func TestSessionCostsPageFailures(t *testing.T) {
	t.Run("远端超时只保留已冻结金额且不拖慢列表", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: pageSandboxes()}
		reader := &fakeCostReader{delay: 5 * time.Second}
		costs, _ := newTestSessionCosts(store, reader)
		started := time.Now()
		got := costs.SessionCosts(context.Background(), pageSessions)
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("slow page: %v", elapsed)
		}
		if len(got) != 1 || got[pageSessionB.UUID].Amount != "2.000000" || got[pageSessionB.UUID].Provisional {
			t.Fatalf("costs = %+v", got)
		}
	})
	t.Run("远端失败时回落到过期缓存", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: pageSandboxes()}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "1.000000", "CNY", false)}}
		costs, now := newTestSessionCosts(store, reader)
		costs.SessionCosts(context.Background(), pageSessions)
		*now = now.Add(time.Minute)
		reader.mu.Lock()
		reader.err = errors.New("503")
		reader.mu.Unlock()
		got := costs.SessionCosts(context.Background(), pageSessions)
		if got[testSession.UUID].Amount != "1.000000" || got[pageSessionB.UUID].Amount != "2.000000" {
			t.Fatalf("costs = %+v", got)
		}
		if _, found := got[pageSessionC.UUID]; found {
			t.Fatalf("unpriced session returned: %+v", got)
		}
	})
	t.Run("数据库失败时整页省略", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, listErr: errors.New("db down")}
		costs, _ := newTestSessionCosts(store, &fakeCostReader{})
		if got := costs.SessionCosts(context.Background(), pageSessions); len(got) != 0 {
			t.Fatalf("costs = %+v", got)
		}
	})
}

func TestSessionCostsPageSuccess(t *testing.T) {
	t.Run("整页一次查库一次远端调用", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: pageSandboxes()}
		reader := &fakeCostReader{items: []CurrentCostObservation{
			sandboxCost("sbx_a", "1.000000", "CNY", false),
			sandboxCost("sbx_c", "0.500000", "CNY", true),
		}}
		costs, _ := newTestSessionCosts(store, reader)
		got := costs.SessionCosts(context.Background(), pageSessions)
		if store.listCalls != 1 || len(store.queried[0]) != 3 || reader.calls != 1 {
			t.Fatalf("list=%d queried=%v calls=%d", store.listCalls, store.queried, reader.calls)
		}
		if !slices.Equal(reader.lastID, []string{"sbx_a", "sbx_c"}) {
			t.Fatalf("queried ids = %v", reader.lastID)
		}
		if got[testSession.UUID].Amount != "1.000000" || !got[testSession.UUID].Provisional {
			t.Fatalf("session a = %+v", got[testSession.UUID])
		}
		if got[pageSessionB.UUID].Amount != "2.000000" || got[pageSessionC.UUID].Amount != "0.500000" || got[pageSessionC.UUID].Provisional {
			t.Fatalf("costs = %+v", got)
		}
		if len(store.recorded) != 1 || store.recorded[0].SandboxUUID != "c" {
			t.Fatalf("recorded = %+v", store.recorded)
		}
	})
	t.Run("冻结金额直接复用不调用远端", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: pageSandboxes()[1:2]}
		reader := &fakeCostReader{}
		costs, _ := newTestSessionCosts(store, reader)
		got := costs.SessionCosts(context.Background(), pageSessions)
		if reader.calls != 0 || got[pageSessionB.UUID].Amount != "2.000000" || len(got) != 1 {
			t.Fatalf("calls=%d costs=%+v", reader.calls, got)
		}
	})
	t.Run("TTL 内命中缓存不再查库", func(t *testing.T) {
		store := &fakeSessionStore{stateFound: true, sandboxes: pageSandboxes()}
		reader := &fakeCostReader{items: []CurrentCostObservation{sandboxCost("sbx_a", "1.000000", "CNY", false)}}
		costs, _ := newTestSessionCosts(store, reader)
		costs.SessionCosts(context.Background(), pageSessions)
		costs.SessionCost(context.Background(), testSession)
		costs.SessionCosts(context.Background(), pageSessions)
		if store.listCalls != 1 || reader.calls != 1 {
			t.Fatalf("list=%d calls=%d", store.listCalls, reader.calls)
		}
	})
}
