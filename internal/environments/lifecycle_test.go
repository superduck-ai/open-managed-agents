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
