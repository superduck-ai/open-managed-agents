package environments

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type lifecycleSweepFixture struct {
	t         *testing.T
	lifecycle *SandboxLifecycle
	logs      *prebuildLogRecorder
	pages     [][]db.SandboxReclaimTarget
	failPage  int
	listErr   error
	insertErr error
	calls     int
	batches   [][]sandboxReclaimArgs
}

func newLifecycleSweepFixture(t *testing.T, cfg config.SandboxLifecycleConfig, targets []db.SandboxReclaimTarget) *lifecycleSweepFixture {
	t.Helper()
	logs := &prebuildLogRecorder{}
	return &lifecycleSweepFixture{
		t:         t,
		lifecycle: NewSandboxLifecycle(nil, nil, cfg, slog.New(logs)),
		logs:      logs,
		pages:     lifecycleSweepPages(targets),
		failPage:  -1,
	}
}

func lifecycleSweepPages(targets []db.SandboxReclaimTarget) [][]db.SandboxReclaimTarget {
	pages := slices.Collect(slices.Chunk(targets, lifecycleBatchSize))
	if len(targets)%lifecycleBatchSize == 0 {
		pages = append(pages, nil)
	}
	return pages
}

func (f *lifecycleSweepFixture) list(_ context.Context, after string) ([]db.SandboxReclaimTarget, error) {
	page := f.calls
	f.calls++
	if page >= len(f.pages) {
		f.t.Fatalf("unexpected page %d with cursor %q", page, after)
	}
	want := ""
	if page > 0 {
		previous := f.pages[page-1]
		want = previous[len(previous)-1].SandboxUUID
	}
	if after != want {
		f.t.Fatalf("page %d cursor = %q, want %q", page, after, want)
	}
	if page == f.failPage {
		return nil, f.listErr
	}
	return f.pages[page], nil
}

func (f *lifecycleSweepFixture) insert(_ context.Context, jobs []river.InsertManyParams) error {
	if f.insertErr != nil {
		return f.insertErr
	}
	batch := make([]sandboxReclaimArgs, 0, len(jobs))
	for _, job := range jobs {
		batch = append(batch, job.Args.(sandboxReclaimArgs))
	}
	f.batches = append(f.batches, batch)
	return nil
}

func (f *lifecycleSweepFixture) sweep() error {
	f.t.Helper()
	return f.lifecycle.sweepReclaimCandidates(f.t.Context(), f.list, f.insert)
}

func (f *lifecycleSweepFixture) assertNoLogs() {
	f.t.Helper()
	if len(f.logs.records) != 0 {
		f.t.Fatalf("records = %v", f.logs.records)
	}
}

func lifecycleSweepTargets(count, workspaces int) []db.SandboxReclaimTarget {
	targets := make([]db.SandboxReclaimTarget, 0, count)
	for i := range count {
		targets = append(targets, db.SandboxReclaimTarget{
			OrganizationUUID: "org",
			WorkspaceUUID:    fmt.Sprintf("workspace-%d", i%workspaces),
			SandboxUUID:      fmt.Sprintf("sandbox-%04d", i),
		})
	}
	return targets
}

func lifecycleBatchSizes(batches [][]sandboxReclaimArgs) []int {
	sizes := make([]int, 0, len(batches))
	for _, batch := range batches {
		sizes = append(sizes, len(batch))
	}
	return sizes
}

func dryRunLifecycleConfig() config.SandboxLifecycleConfig {
	return config.SandboxLifecycleConfig{Enabled: true, DryRun: true, IdleTimeout: 30 * time.Minute}
}

func TestSweepReclaimCandidatesReturnsFirstPageErrorWithoutSummary(t *testing.T) {
	fixture := newLifecycleSweepFixture(t, dryRunLifecycleConfig(), nil)
	fixture.failPage, fixture.listErr = 0, errors.New("list failed")
	if err := fixture.sweep(); !errors.Is(err, fixture.listErr) {
		t.Fatalf("error = %v", err)
	}
	fixture.assertNoLogs()
}

func TestSweepReclaimCandidatesReturnsLaterPageErrorWithoutPartialSummary(t *testing.T) {
	fixture := newLifecycleSweepFixture(t, dryRunLifecycleConfig(), lifecycleSweepTargets(2*lifecycleBatchSize+50, 3))
	fixture.failPage, fixture.listErr = 1, errors.New("list failed")
	if err := fixture.sweep(); !errors.Is(err, fixture.listErr) {
		t.Fatalf("error = %v", err)
	}
	if fixture.calls != 2 {
		t.Fatalf("calls = %d", fixture.calls)
	}
	fixture.assertNoLogs()
}

func TestSweepReclaimCandidatesReturnsInsertErrorWithoutPartialSummary(t *testing.T) {
	targets := lifecycleSweepTargets(5, 2)
	targets[2].Reclaiming = true
	fixture := newLifecycleSweepFixture(t, dryRunLifecycleConfig(), targets)
	fixture.insertErr = errors.New("insert failed")
	if err := fixture.sweep(); !errors.Is(err, fixture.insertErr) {
		t.Fatalf("error = %v", err)
	}
	fixture.assertNoLogs()
}

func TestSweepReclaimCandidatesDryRunWithoutCandidatesLogsNothing(t *testing.T) {
	fixture := newLifecycleSweepFixture(t, dryRunLifecycleConfig(), nil)
	if err := fixture.sweep(); err != nil {
		t.Fatal(err)
	}
	fixture.assertNoLogs()
}

func TestSweepReclaimCandidatesWithNewClaimsEnqueuesWithoutSummary(t *testing.T) {
	targets := lifecycleSweepTargets(2*lifecycleBatchSize+5, 3)
	fixture := newLifecycleSweepFixture(t, config.SandboxLifecycleConfig{Enabled: true, IdleTimeout: 30 * time.Minute}, targets)
	if err := fixture.sweep(); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleBatchSizes(fixture.batches); !slices.Equal(got, []int{100, 100, 5}) {
		t.Fatalf("batch sizes = %v", got)
	}
	want := make([]sandboxReclaimArgs, 0, len(targets))
	for _, target := range targets {
		want = append(want, sandboxReclaimArgsForTarget(target))
	}
	if got := slices.Concat(fixture.batches...); !slices.Equal(got, want) {
		t.Fatalf("inserted = %v", got)
	}
	if fixture.calls != 3 {
		t.Fatalf("calls = %d", fixture.calls)
	}
	fixture.assertNoLogs()
}

func TestSweepReclaimCandidatesDryRunLogsSingleBoundedSummary(t *testing.T) {
	targets := lifecycleSweepTargets(2*lifecycleBatchSize+50, 6)
	targets[3].Reclaiming = true
	targets[3].WorkspaceUUID = "workspace-reclaiming"
	targets[lifecycleBatchSize].Orphan = true
	targets[len(targets)-1].WorkspaceUUID = "workspace-last-page"
	fixture := newLifecycleSweepFixture(t, dryRunLifecycleConfig(), targets)
	if err := fixture.sweep(); err != nil {
		t.Fatal(err)
	}
	if fixture.calls != 3 {
		t.Fatalf("calls = %d", fixture.calls)
	}
	wantBatches := [][]sandboxReclaimArgs{
		{sandboxReclaimArgsForTarget(targets[3])},
		{sandboxReclaimArgsForTarget(targets[lifecycleBatchSize])},
	}
	if !slices.EqualFunc(fixture.batches, wantBatches, slices.Equal) {
		t.Fatalf("batches = %v", fixture.batches)
	}
	if len(fixture.logs.records) != 1 {
		t.Fatalf("records = %d", len(fixture.logs.records))
	}
	record := fixture.logs.records[0]
	if record.level != slog.LevelInfo || record.message != "idle sandbox reclaim candidates" {
		t.Fatalf("level=%s message=%q", record.level, record.message)
	}
	if len(record.attrs) != 4 {
		t.Fatalf("attrs = %v", record.attrs)
	}
	if got := record.attrs["candidate_count"]; got != int64(len(targets)-2) {
		t.Fatalf("candidate_count = %v", got)
	}
	if got := record.attrs["workspace_count"]; got != int64(7) {
		t.Fatalf("workspace_count = %v", got)
	}
	if got := record.attrs["idle_timeout"]; got != 30*time.Minute {
		t.Fatalf("idle_timeout = %v", got)
	}
	want := []string{
		"sandbox-0000", "sandbox-0001", "sandbox-0002", "sandbox-0004", "sandbox-0005",
		"sandbox-0006", "sandbox-0007", "sandbox-0008", "sandbox-0009", "sandbox-0010",
	}
	if got, ok := record.attrs["sample_sandbox_ids"].([]string); !ok || !slices.Equal(got, want) {
		t.Fatalf("sample_sandbox_ids = %v", record.attrs["sample_sandbox_ids"])
	}
}

type fakePoolSweepStore struct {
	reservations    []db.StalePoolReservation
	retired         []string
	recordedOrphans []string
	draining        []db.SandboxPoolEntry
	orphansToClaim  []db.SandboxPoolEntry
	expiredToClaim  []db.SandboxPoolEntry
	touched         []string
	destroyed       []string
	listDrainingCnt int
}

func (s *fakePoolSweepStore) ReconcileExpiredRunningSandboxes(context.Context, time.Time, int) (int, error) {
	return 0, nil
}
func (s *fakePoolSweepStore) ListStalePoolReservations(context.Context, time.Time, int) ([]db.StalePoolReservation, error) {
	return slices.Clone(s.reservations), nil
}
func (s *fakePoolSweepStore) RecordOrphanDrainingPoolSandbox(_ context.Context, key db.SandboxPoolKey, providerSandboxID string) error {
	s.recordedOrphans = append(s.recordedOrphans, providerSandboxID)
	s.draining = append(s.draining, db.SandboxPoolEntry{
		OrganizationUUID: key.OrganizationUUID, WorkspaceUUID: key.WorkspaceUUID,
		EnvironmentUUID: key.EnvironmentUUID, Template: key.Template,
		NetworkPolicyHash: key.NetworkPolicyHash, ProviderSandboxID: providerSandboxID,
		State: "draining", UpdatedAt: time.Now().UTC(),
	})
	return nil
}
func (s *fakePoolSweepStore) RetireStalePoolReservation(_ context.Context, _, _, sandboxUUID string) (bool, error) {
	s.retired = append(s.retired, sandboxUUID)
	return true, nil
}
func (s *fakePoolSweepStore) ClaimOrphanedLeasedPooledSandboxes(context.Context, time.Time, int) ([]db.SandboxPoolEntry, error) {
	claimed := slices.Clone(s.orphansToClaim)
	s.orphansToClaim = nil
	s.draining = append(s.draining, claimed...)
	return claimed, nil
}
func (s *fakePoolSweepStore) ClaimExpiredPooledSandboxes(context.Context, time.Time, int) ([]db.SandboxPoolEntry, error) {
	claimed := slices.Clone(s.expiredToClaim)
	s.expiredToClaim = nil
	s.draining = append(s.draining, claimed...)
	return claimed, nil
}
func (s *fakePoolSweepStore) ListDrainingPooledSandboxes(_ context.Context, limit int) ([]db.SandboxPoolEntry, error) {
	s.listDrainingCnt++
	ordered := slices.Clone(s.draining)
	slices.SortFunc(ordered, func(a, b db.SandboxPoolEntry) int {
		return a.UpdatedAt.Compare(b.UpdatedAt)
	})
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	return ordered, nil
}
func (s *fakePoolSweepStore) TouchDrainingPoolSandbox(_ context.Context, _, _, providerSandboxID string) error {
	s.touched = append(s.touched, providerSandboxID)
	for i := range s.draining {
		if s.draining[i].ProviderSandboxID == providerSandboxID {
			s.draining[i].UpdatedAt = time.Now().UTC()
		}
	}
	return nil
}
func (s *fakePoolSweepStore) MarkPoolSandboxDestroyedByProviderID(_ context.Context, _, _, providerSandboxID string) error {
	s.destroyed = append(s.destroyed, providerSandboxID)
	s.draining = slices.DeleteFunc(s.draining, func(e db.SandboxPoolEntry) bool {
		return e.ProviderSandboxID == providerSandboxID
	})
	return nil
}

type fakePoolSweepProvider struct {
	bySandboxUUID map[string][]string
	findErr       error
	findDelay     time.Duration
	failKillIDs   map[string]bool
	killed        []string
}

func (p *fakePoolSweepProvider) FindSandboxesByMetadata(ctx context.Context, metadata map[string]string) ([]string, error) {
	if p.findDelay > 0 {
		timer := time.NewTimer(p.findDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if p.findErr != nil {
		return nil, p.findErr
	}
	return slices.Clone(p.bySandboxUUID[metadata["oma_sandbox_uuid"]]), nil
}
func (p *fakePoolSweepProvider) Kill(_ context.Context, sandboxID string) error {
	p.killed = append(p.killed, sandboxID)
	if p.failKillIDs[sandboxID] {
		return errors.New("temporary provider kill error")
	}
	return nil
}

func TestReclaimPooledSandboxesReconcilesStaleAndFailedReservationsIntoDrainQueue(t *testing.T) {
	lifecycle := NewSandboxLifecycle(nil, nil, config.SandboxLifecycleConfig{
		Enabled: true, DryRun: false, PoolEnabled: true, PoolIdleTTL: time.Minute,
	}, slog.New(slog.DiscardHandler))

	now := time.Now().UTC()
	store := &fakePoolSweepStore{
		draining: []db.SandboxPoolEntry{
			{ProviderSandboxID: "prov-old-backlog", State: "draining", UpdatedAt: now.Add(-2 * time.Minute)},
		},
		reservations: []db.StalePoolReservation{
			{SandboxUUID: "sbx-crashed-creating", OrganizationUUID: "org", WorkspaceUUID: "ws", EnvironmentUUID: "env", Template: "tpl", NetworkPolicyHash: "h1"},
			{SandboxUUID: "sbx-timedout-failed", OrganizationUUID: "org", WorkspaceUUID: "ws", EnvironmentUUID: "env", Template: "tpl", NetworkPolicyHash: "h1"},
		},
	}
	provider := &fakePoolSweepProvider{
		bySandboxUUID: map[string][]string{
			"sbx-crashed-creating": {"prov-orphan-1"},
			"sbx-timedout-failed":  {"prov-orphan-2"},
		},
		failKillIDs: map[string]bool{"prov-orphan-2": true},
	}

	if err := lifecycle.reclaimPooledSandboxesWith(t.Context(), store, provider); err != nil {
		t.Fatalf("reclaimPooledSandboxesWith() error = %v", err)
	}
	if !slices.Equal(store.retired, []string{"sbx-crashed-creating", "sbx-timedout-failed"}) {
		t.Fatalf("retired = %v, want both reservations retired after enqueueing to draining", store.retired)
	}
	if !slices.Equal(store.recordedOrphans, []string{"prov-orphan-1", "prov-orphan-2"}) {
		t.Fatalf("recordedOrphans = %v, want both discovered VMs enqueued into draining", store.recordedOrphans)
	}
	wantOrder := []string{"prov-old-backlog", "prov-orphan-1", "prov-orphan-2"}
	if !slices.Equal(provider.killed, wantOrder) {
		t.Fatalf("kill order = %v, want %v (older backlog first, each entry attempted once)", provider.killed, wantOrder)
	}

	storeErr := &fakePoolSweepStore{
		reservations: []db.StalePoolReservation{{SandboxUUID: "sbx-lookup-err", OrganizationUUID: "org", WorkspaceUUID: "ws"}},
	}
	providerErr := &fakePoolSweepProvider{findErr: errors.New("provider unavailable")}
	if err := lifecycle.reclaimPooledSandboxesWith(t.Context(), storeErr, providerErr); err != nil {
		t.Fatalf("reclaimPooledSandboxesWith() error = %v", err)
	}
	if len(storeErr.retired) != 0 {
		t.Fatalf("reservation retired despite failed provider lookup: %v", storeErr.retired)
	}
}

func TestReclaimPooledSandboxesSlowLookupDoesNotStarveOlderDrainAndNeverDoubleRetries(t *testing.T) {
	lifecycle := NewSandboxLifecycle(nil, nil, config.SandboxLifecycleConfig{
		Enabled: true, DryRun: false, PoolEnabled: true, PoolIdleTTL: time.Minute,
	}, slog.New(slog.DiscardHandler))

	now := time.Now().UTC()
	store := &fakePoolSweepStore{
		reservations: []db.StalePoolReservation{
			{SandboxUUID: "sbx-slow-lookup", OrganizationUUID: "org", WorkspaceUUID: "ws", EnvironmentUUID: "env", Template: "tpl", NetworkPolicyHash: "h1"},
		},
		draining: []db.SandboxPoolEntry{
			{ProviderSandboxID: "prov-old-retry", State: "draining", UpdatedAt: now.Add(-2 * time.Minute)},
		},
		orphansToClaim: []db.SandboxPoolEntry{
			{ProviderSandboxID: "prov-new-fast-fail", State: "draining", UpdatedAt: now},
		},
		expiredToClaim: []db.SandboxPoolEntry{
			{ProviderSandboxID: "prov-new-expired", State: "draining", UpdatedAt: now.Add(time.Millisecond)},
		},
	}
	provider := &fakePoolSweepProvider{
		bySandboxUUID: map[string][]string{"sbx-slow-lookup": {"prov-never-reached"}},
		findDelay:     200 * time.Millisecond,
		failKillIDs:   map[string]bool{"prov-new-fast-fail": true},
	}

	if err := lifecycle.reclaimPooledSandboxesWithBudgets(t.Context(), store, provider, 2*time.Second, 30*time.Millisecond); err != nil {
		t.Fatalf("reclaimPooledSandboxesWithBudgets() error = %v", err)
	}
	if store.listDrainingCnt != 1 {
		t.Fatalf("ListDraining calls = %d, want 1", store.listDrainingCnt)
	}
	if len(store.retired) != 0 {
		t.Fatalf("slow timed-out reservation must not retire: %v", store.retired)
	}
	wantOrder := []string{"prov-old-retry", "prov-new-fast-fail", "prov-new-expired"}
	if !slices.Equal(provider.killed, wantOrder) {
		t.Fatalf("kill order = %v, want %v (older retry ran despite slow lookup, fast failure not retried twice)", provider.killed, wantOrder)
	}
	if !slices.Equal(store.touched, []string{"prov-new-fast-fail"}) {
		t.Fatalf("touched = %v, want [prov-new-fast-fail]", store.touched)
	}
	if !slices.Equal(store.destroyed, []string{"prov-old-retry", "prov-new-expired"}) {
		t.Fatalf("destroyed = %v, want [prov-old-retry prov-new-expired]", store.destroyed)
	}
}
