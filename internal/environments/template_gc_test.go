package environments

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type recordedRequest struct {
	method, path, rawQuery, authorization string
}

func newFakeCubeDeleteServer(t *testing.T, status int) (*httptest.Server, *[]recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []recordedRequest
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, recordedRequest{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization")})
		mu.Unlock()
		if status == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"secret":"raw provider body"}`))
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func tlsDeleter(server *httptest.Server, timeout time.Duration) *cubeSandboxTemplateDeleter {
	client := server.Client()
	client.Timeout = timeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return newCubeSandboxTemplateDeleter(server.URL, "api-key", client)
}

func TestCubeSandboxTemplateDeleterHTTPContract(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   templateDeleteOutcome
	}{
		{http.StatusBadRequest, templateDeleteFailed},
		{http.StatusMethodNotAllowed, templateDeleteFailed},
		{http.StatusNotImplemented, templateDeleteFailed},
		{http.StatusUnauthorized, templateDeferredAuth},
		{http.StatusForbidden, templateDeferredAuth},
		{http.StatusFound, templateDeferredAuth},
		{http.StatusConflict, templateDeferredConflict},
		{http.StatusTooManyRequests, templateDeferredTransient},
		{http.StatusRequestTimeout, templateDeferredTransient},
		{http.StatusInternalServerError, templateDeferredTransient},
		{http.StatusBadGateway, templateDeferredTransient},
		{http.StatusServiceUnavailable, templateDeferredTransient},
		{http.StatusGatewayTimeout, templateDeferredTransient},
		{http.StatusNotFound, templateAbsent},
		{http.StatusOK, templateDeleted},
		{http.StatusNoContent, templateDeleted},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server, requests := newFakeCubeDeleteServer(t, tc.status)
			status, err := tlsDeleter(server, time.Second).Delete(context.Background(), "tpl-abc123")
			if err != nil {
				t.Fatal(err)
			}
			result := classifyTemplateDelete(status, err)
			if result.outcome != tc.want || result.status != tc.status {
				t.Fatalf("classification = %+v, want %s", result, tc.want)
			}
			if strings.Contains(result.reason, "secret") {
				t.Fatalf("reason leaked provider body: %q", result.reason)
			}
			got := (*requests)[0]
			if len(*requests) != 1 || got.method != http.MethodDelete || got.path != "/templates/tpl-abc123" || got.rawQuery != "sync=true" || got.authorization != "Bearer api-key" {
				t.Fatalf("requests = %+v", *requests)
			}
		})
	}
}

func TestCubeSandboxTemplateDeleterTransportFailures(t *testing.T) {
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer slow.Close()
	status, err := tlsDeleter(slow, 50*time.Millisecond).Delete(context.Background(), "tpl-abc")
	result := classifyTemplateDelete(status, err)
	if err == nil || result.outcome != templateDeferredTransient || result.reason != "provider request timed out" {
		t.Fatalf("timeout = %+v %v", result, err)
	}
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	status, err = newCubeSandboxTemplateDeleter(url, "key", nil).Delete(context.Background(), "tpl-abc")
	if result := classifyTemplateDelete(status, err); err == nil || result.outcome != templateDeferredTransient || result.reason != "provider request failed" {
		t.Fatalf("connection refused = %+v %v", result, err)
	}
	deleter := newCubeSandboxTemplateDeleter("https://cube.example", "key", nil)
	if deleter.client.Timeout != templateDeleteHTTPTimeout || deleter.client.CheckRedirect == nil {
		t.Fatalf("default client = %+v", deleter.client)
	}
}

func TestIsDeletableCubeTemplateID(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"", false},
		{"tpl-", false},
		{"managed-agent-sandbox", false},
		{"tpl-base", false},
		{"snap-abc", false},
		{"custom-alias", false},
		{"tpl-bad_char", false},
		{"tpl-../x", false},
		{"tpl-a/b", false},
		{"tpl-a b", false},
		{"tpl-a?b", false},
		{"tpl-abc123", true},
		{"tpl-ABC-123", true},
	} {
		if got := isDeletableCubeTemplateID(tc.id, "tpl-base"); got != tc.want {
			t.Fatalf("isDeletableCubeTemplateID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
	if !isDeletableCubeTemplateID("tpl-base", "") {
		t.Fatal("empty configured default must not protect tpl-base")
	}
}

func TestTemplateRetryBackoff(t *testing.T) {
	base, maximum := 2*time.Minute, time.Hour
	for attempt, want := range map[int]time.Duration{
		0: 2 * time.Minute, 1: 2 * time.Minute, 2: 4 * time.Minute, 3: 8 * time.Minute, 4: 16 * time.Minute,
		5: 32 * time.Minute, 6: time.Hour, 7: time.Hour, 100: time.Hour,
	} {
		if got := templateRetryBackoff(base, maximum, attempt); got != want {
			t.Fatalf("backoff(%d) = %s, want %s", attempt, got, want)
		}
	}
	if got := templateRetryBackoff(time.Duration(1<<62), time.Hour, 10); got != time.Hour {
		t.Fatalf("overflow backoff = %s", got)
	}
}

func TestNewTemplateGCEligibleEndpoints(t *testing.T) {
	cfg := config.Config{E2B: config.E2BConfig{APIURL: "https://CUBE.example:443/", Template: "tpl-base"}}
	cfg.EnvironmentPrebuilds.TemplateGC = config.TemplateGCConfig{AdoptedAPIURLs: []string{"https://cube.example", "https://old.example"}}
	gc := NewTemplateGC(nil, cfg, nil)
	if gc.apiURL != "https://cube.example" || strings.Join(gc.eligible, ",") != "https://cube.example,https://old.example" {
		t.Fatalf("eligible = %q %v", gc.apiURL, gc.eligible)
	}
	cfg.EnvironmentPrebuilds.TemplateGC.AdoptLegacyTemplates = true
	if gc := NewTemplateGC(nil, cfg, nil); len(gc.eligible) != 3 || gc.eligible[2] != "" {
		t.Fatalf("legacy eligible = %v", gc.eligible)
	}
	if !gc.deletable("tpl-abc") || gc.deletable("tpl-base") {
		t.Fatal("configured base template must be protected")
	}
}

func TestTemplateGCDisabledAndDryRunNeverReclaim(t *testing.T) {
	for _, settings := range []config.TemplateGCConfig{{Enabled: false}, {Enabled: true, DryRun: true}} {
		gc := newTemplateGC(nil, config.Config{EnvironmentPrebuilds: config.EnvironmentPrebuildConfig{TemplateGC: settings}}, "https://cube.example", failingDeleter{t}, nil)
		if err := gc.Reclaim(context.Background(), "workspace", "row"); err != nil {
			t.Fatal(err)
		}
	}
	gc := newTemplateGC(nil, config.Config{}, "", failingDeleter{t}, nil)
	if err := gc.sweep(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	enabled := config.Config{EnvironmentPrebuilds: config.EnvironmentPrebuildConfig{TemplateGC: config.TemplateGCConfig{Enabled: true}}}
	gc = newTemplateGC(nil, enabled, "", failingDeleter{t}, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err := gc.sweep(context.Background(), nil, func(context.Context, []river.InsertManyParams) error {
		t.Fatal("empty e2b.api_url must not enqueue")
		return nil
	}); err != nil || !strings.Contains(logs.String(), `"reason":"e2b_api_url_empty"`) {
		t.Fatalf("empty api url sweep = %v %s", err, logs.String())
	}
}

type failingDeleter struct{ t *testing.T }

func (d failingDeleter) Delete(context.Context, string) (int, error) {
	d.t.Fatal("provider DELETE must not be called")
	return 0, nil
}

type capturedRecord struct {
	level   slog.Level
	message string
	attrs   map[string]any
}

type captureHandler struct {
	mu      *sync.Mutex
	records *[]capturedRecord
}

func (h captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h captureHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h captureHandler) WithGroup(string) slog.Handler            { return h }
func (h captureHandler) Handle(_ context.Context, record slog.Record) error {
	attrs := map[string]any{}
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, capturedRecord{record.Level, record.Message, attrs})
	h.mu.Unlock()
	return nil
}

func newCaptureLogger() (*slog.Logger, *[]capturedRecord) {
	records := &[]capturedRecord{}
	return slog.New(captureHandler{mu: &sync.Mutex{}, records: records}), records
}

func TestTemplateGCOutcomeLogs(t *testing.T) {
	now := time.Date(2026, time.December, 25, 0, 0, 0, 0, time.UTC)
	recent, old := now.Add(-time.Hour), now.Add(-8*24*time.Hour)
	next := now.Add(time.Hour)
	claimed := db.PrebuildTemplate{UUID: "row", OrganizationUUID: "org", WorkspaceUUID: "workspace", EnvironmentUUID: "env", TemplateID: "tpl-a", AttemptCount: 1, UnreferencedAt: &recent}
	for _, tc := range []struct {
		name      string
		template  db.PrebuildTemplate
		result    templateDeleteResult
		update    db.TemplateReclamationResult
		level     slog.Level
		message   string
		wantError bool
	}{
		{"deleted", claimed, classifyTemplateDelete(204, nil), db.TemplateReclamationResult{Now: now}, slog.LevelInfo, "environment template reclaimed", false},
		{"absent", claimed, classifyTemplateDelete(404, nil), db.TemplateReclamationResult{Now: now}, slog.LevelWarn, "environment template absent on provider", false},
		{"conflict recent", claimed, classifyTemplateDelete(409, nil), db.TemplateReclamationResult{Now: now, NextAttemptAt: &next}, slog.LevelInfo, "environment template reclamation deferred", true},
		{"conflict aged", db.PrebuildTemplate{TemplateID: "tpl-a", AttemptCount: 9, UnreferencedAt: &old}, classifyTemplateDelete(409, nil), db.TemplateReclamationResult{Now: now, NextAttemptAt: &next}, slog.LevelWarn, "environment template reclamation deferred", true},
		{"transient", claimed, classifyTemplateDelete(503, nil), db.TemplateReclamationResult{Now: now, NextAttemptAt: &next}, slog.LevelWarn, "environment template reclamation retryable error", true},
		{"transient repeated", db.PrebuildTemplate{TemplateID: "tpl-a", AttemptCount: 5}, classifyTemplateDelete(0, errors.New("dial")), db.TemplateReclamationResult{Now: now, NextAttemptAt: &next}, slog.LevelError, "environment template reclamation retryable error", true},
		{"auth", claimed, classifyTemplateDelete(401, nil), db.TemplateReclamationResult{Now: now, NextAttemptAt: &next}, slog.LevelError, "environment template reclamation provider auth error", true},
		{"failed", claimed, classifyTemplateDelete(400, nil), db.TemplateReclamationResult{Now: now}, slog.LevelError, "environment template reclamation permanently failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, records := newCaptureLogger()
			gc := &TemplateGC{logger: logger}
			gc.logOutcome(context.Background(), tc.template, tc.result, tc.update, true)
			if len(*records) != 1 {
				t.Fatalf("records = %+v", *records)
			}
			record := (*records)[0]
			if record.level != tc.level || record.message != tc.message || record.attrs["outcome"] != string(tc.result.outcome) {
				t.Fatalf("record = %+v", record)
			}
			if _, ok := record.attrs["error"]; ok != tc.wantError {
				t.Fatalf("error attribute presence = %v in %+v", ok, record.attrs)
			}
			for key, value := range record.attrs {
				if text, ok := value.(string); ok && (strings.Contains(text, "secret") || strings.Contains(text, "api-key")) {
					t.Fatalf("attribute %s leaked sensitive data: %q", key, text)
				}
			}
		})
	}
	logger, records := newCaptureLogger()
	(&TemplateGC{logger: logger}).logOutcome(context.Background(), claimed, classifyTemplateDelete(204, nil), db.TemplateReclamationResult{Now: now}, false)
	if (*records)[0].level != slog.LevelDebug || (*records)[0].attrs["reason"] != "attempt_superseded" {
		t.Fatalf("superseded completion = %+v", (*records)[0])
	}
}

func TestTemplateGCSkippedLogs(t *testing.T) {
	for outcome, level := range map[db.TemplateReclamationOutcome]slog.Level{
		db.TemplateReclamationProtected:               slog.LevelError,
		db.TemplateReclamationCrossWorkspaceReference: slog.LevelError,
		db.TemplateReclamationBlockingSandbox:         slog.LevelDebug,
		db.TemplateReclamationArchivedUnbound:         slog.LevelDebug,
		db.TemplateReclamationNotDue:                  slog.LevelDebug,
	} {
		logger, records := newCaptureLogger()
		(&TemplateGC{logger: logger}).logSkipped(context.Background(), db.TemplateReclamation{Outcome: outcome, Template: db.PrebuildTemplate{TemplateID: "tpl-a"}})
		if record := (*records)[0]; record.level != level || record.attrs["reason"] != string(outcome) || record.attrs["template_id"] != "tpl-a" {
			t.Fatalf("%s record = %+v", outcome, record)
		}
	}
}

func TestTemplateDryRunSummary(t *testing.T) {
	summary := templateDryRunSummary{workspaces: map[string]struct{}{}}
	eligible := []string{"https://cube.example"}
	for _, template := range []db.PrebuildTemplate{
		{TemplateID: "tpl-a", WorkspaceUUID: "w1", APIURL: "https://cube.example"},
		{TemplateID: "tpl-b", WorkspaceUUID: "w1", APIURL: ""},
		{TemplateID: "tpl-c", WorkspaceUUID: "w2", APIURL: "https://other.example"},
	} {
		summary.add(template, eligible)
	}
	if summary.candidates != 1 || summary.skippedLegacy != 1 || summary.skippedOtherEndpoint != 1 || summary.legacy != 0 || len(summary.workspaces) != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	summary = templateDryRunSummary{workspaces: map[string]struct{}{}}
	summary.add(db.PrebuildTemplate{TemplateID: "tpl-b", WorkspaceUUID: "w1"}, append(eligible, ""))
	if summary.candidates != 1 || summary.legacy != 1 || summary.samples[0] != "tpl-b" {
		t.Fatalf("legacy summary = %+v", summary)
	}
}

func TestCheckpointLedgerTransition(t *testing.T) {
	job := int64(42)
	other := int64(43)
	now := time.Now()
	jobRow := &river.Job[prebuildJobArgs]{JobRow: &rivertype.JobRow{ID: job}}
	for _, tc := range []struct {
		name          string
		env           db.Environment
		found         bool
		output        prebuildJobOutput
		failed        bool
		state, reason string
	}{
		{"missing", db.Environment{}, false, prebuildJobOutput{}, false, db.PrebuildTemplatePendingDelete, "environment_deleted"},
		{"deleted", db.Environment{BuildJobID: &job, DeletedAt: &now}, true, prebuildJobOutput{TemplateID: "tpl"}, false, db.PrebuildTemplatePendingDelete, "environment_deleted"},
		{"archived", db.Environment{BuildJobID: &job, ArchivedAt: &now}, true, prebuildJobOutput{}, false, db.PrebuildTemplatePendingDelete, "environment_archived"},
		{"cleared", db.Environment{}, true, prebuildJobOutput{}, false, db.PrebuildTemplatePendingDelete, "build_superseded"},
		{"replaced", db.Environment{BuildJobID: &other}, true, prebuildJobOutput{}, false, db.PrebuildTemplatePendingDelete, "build_superseded"},
		{"cancelled", db.Environment{BuildJobID: &job}, true, prebuildJobOutput{CancelRequested: true}, false, db.PrebuildTemplatePendingDelete, "build_cancelled"},
		{"bound", db.Environment{BuildJobID: &job}, true, prebuildJobOutput{TemplateID: "tpl"}, false, db.PrebuildTemplateActive, ""},
		{"failed", db.Environment{BuildJobID: &job}, true, prebuildJobOutput{}, true, db.PrebuildTemplatePendingDelete, "build_failed"},
		{"uncertain", db.Environment{BuildJobID: &job}, true, prebuildJobOutput{OutcomeUncertain: true}, false, db.PrebuildTemplatePendingDelete, "build_uncertain"},
		{"running", db.Environment{BuildJobID: &job}, true, prebuildJobOutput{}, false, db.PrebuildTemplateBuilding, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := prebuildTask{job: jobRow, output: tc.output, failed: tc.failed}
			state, reason := checkpointLedgerTransition(tc.env, tc.found, task)
			if state != tc.state || reason != tc.reason {
				t.Fatalf("transition = (%s, %s), want (%s, %s)", state, reason, tc.state, tc.reason)
			}
		})
	}
}

func TestPrebuildSupersededMatchesResolveEligibility(t *testing.T) {
	job, other := int64(42), int64(43)
	now := time.Now()
	resolveEligible := func(env db.Environment, found bool) bool {
		return found && env.DeletedAt == nil && env.ArchivedAt == nil && env.BuildJobID != nil && *env.BuildJobID == job
	}
	for _, found := range []bool{false, true} {
		for _, deleted := range []*time.Time{nil, &now} {
			for _, archived := range []*time.Time{nil, &now} {
				for _, build := range []*int64{nil, &job, &other} {
					env := db.Environment{DeletedAt: deleted, ArchivedAt: archived, BuildJobID: build}
					if prebuildSuperseded(env, found, job) != !resolveEligible(env, found) {
						t.Fatalf("superseded mismatch for found=%v env=%+v", found, env)
					}
				}
			}
		}
	}
}

func TestCubeSandboxTemplateBuilderTemplateID(t *testing.T) {
	builder := &cubeSandboxTemplateBuilder{}
	ref := encodeJobRef(cubeSandboxBuildRef{TemplateID: "tpl-a", JobID: "job-a"})
	if template, job := builder.TemplateID(ref); template != "tpl-a" || job != "job-a" {
		t.Fatalf("TemplateID() = %q %q", template, job)
	}
	for _, invalid := range []buildJobRef{"", "not-json"} {
		if template, job := builder.TemplateID(invalid); template != "" || job != "" {
			t.Fatalf("TemplateID(%q) = %q %q", invalid, template, job)
		}
	}
}

func TestPersistSubmittedCheckpointSurvivesShutdown(t *testing.T) {
	t.Run("live context writes once", func(t *testing.T) {
		calls := 0
		superseded, err := persistSubmittedCheckpoint(context.Background(), func(context.Context) (bool, error) {
			calls++
			return true, nil
		})
		if err != nil || !superseded || calls != 1 {
			t.Fatalf("live write = %v %v calls=%d", superseded, err, calls)
		}
	})
	t.Run("cancellation during the write retries on a detached context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var contexts []context.Context
		started := time.Now()
		_, err := persistSubmittedCheckpoint(ctx, func(writeCtx context.Context) (bool, error) {
			contexts = append(contexts, writeCtx)
			if len(contexts) == 1 {
				cancel()
				<-writeCtx.Done()
				return false, writeCtx.Err()
			}
			return false, writeCtx.Err()
		})
		if err != nil || len(contexts) != 2 || contexts[0].Err() == nil || time.Since(started) > checkpointShutdownGrace {
			t.Fatalf("interrupted write = %v calls=%d elapsed=%s", err, len(contexts), time.Since(started))
		}
		if deadline, ok := contexts[1].Deadline(); !ok || deadline.Sub(started) > checkpointShutdownGrace+time.Second {
			t.Fatalf("grace context deadline = %v %v", deadline, ok)
		}
	})
	t.Run("transient error inside the grace window is retried", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		started := time.Now()
		superseded, err := persistSubmittedCheckpoint(ctx, func(writeCtx context.Context) (bool, error) {
			calls++
			if writeCtx.Err() != nil {
				return false, writeCtx.Err()
			}
			if calls < 3 {
				return false, errors.New("connection reset")
			}
			return true, nil
		})
		if err != nil || !superseded || calls != 3 || time.Since(started) >= checkpointShutdownGrace {
			t.Fatalf("grace retries = %v %v calls=%d elapsed=%s", superseded, err, calls, time.Since(started))
		}
	})
	t.Run("grace window is bounded", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits for the full shutdown grace")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		started := time.Now()
		_, err := persistSubmittedCheckpoint(ctx, func(context.Context) (bool, error) { return false, errors.New("database down") })
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > checkpointShutdownGrace+time.Second {
			t.Fatalf("bounded grace = %v after %s", err, time.Since(started))
		}
	})
}

func TestEligibleTemplateAPIURLs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		apiURL string
		gc     config.TemplateGCConfig
		want   []string
	}{
		{"empty endpoint adds nothing", "", config.TemplateGCConfig{}, nil},
		{"empty endpoint keeps legacy opt in explicit", "", config.TemplateGCConfig{AdoptLegacyTemplates: true}, []string{""}},
		{"adopted endpoints are normalized and deduplicated", "https://cube.example",
			config.TemplateGCConfig{AdoptedAPIURLs: []string{" https://CUBE.example:443/ ", "", "https://OLD.example/", "https://old.example"}},
			[]string{"https://cube.example", "https://old.example"}},
		{"legacy appended once", "https://cube.example", config.TemplateGCConfig{AdoptLegacyTemplates: true, AdoptedAPIURLs: []string{""}},
			[]string{"https://cube.example", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := eligibleTemplateAPIURLs(tc.apiURL, tc.gc); strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) {
				t.Fatalf("eligible = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTemplateGCEmptyEndpointNeverReclaims(t *testing.T) {
	cfg := config.Config{EnvironmentPrebuilds: config.EnvironmentPrebuildConfig{TemplateGC: config.TemplateGCConfig{Enabled: true}}}
	gc := NewTemplateGC(nil, cfg, nil)
	if gc.apiURL != "" || len(gc.eligible) != 0 || gc.active() {
		t.Fatalf("empty endpoint gc = %q %q active=%v", gc.apiURL, gc.eligible, gc.active())
	}
	gc.deleter = failingDeleter{t}
	if err := gc.Reclaim(context.Background(), "workspace", "row"); err != nil {
		t.Fatal(err)
	}
}

func TestStaleBuildingOrphaned(t *testing.T) {
	for _, tc := range []struct {
		name     string
		row      *rivertype.JobRow
		err      error
		orphaned bool
		wantErr  bool
	}{
		{"lookup failure", nil, errors.New("database unavailable"), false, true},
		{"available", &rivertype.JobRow{State: rivertype.JobStateAvailable}, nil, false, false},
		{"running", &rivertype.JobRow{State: rivertype.JobStateRunning}, nil, false, false},
		{"scheduled", &rivertype.JobRow{State: rivertype.JobStateScheduled}, nil, false, false},
		{"retryable", &rivertype.JobRow{State: rivertype.JobStateRetryable}, nil, false, false},
		{"completed", &rivertype.JobRow{State: rivertype.JobStateCompleted}, nil, true, false},
		{"cancelled", &rivertype.JobRow{State: rivertype.JobStateCancelled}, nil, true, false},
		{"discarded", &rivertype.JobRow{State: rivertype.JobStateDiscarded}, nil, true, false},
		{"purged", nil, river.ErrNotFound, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orphaned, err := staleBuildingOrphaned(tc.row, tc.err)
			if orphaned != tc.orphaned || (err != nil) != tc.wantErr {
				t.Fatalf("staleBuildingOrphaned = %v %v", orphaned, err)
			}
		})
	}
}

func TestApplyRemoteStatus(t *testing.T) {
	job := int64(42)
	jobRow := &river.Job[prebuildJobArgs]{JobRow: &rivertype.JobRow{ID: job}}
	env := db.Environment{BuildJobID: &job}
	for _, tc := range []struct {
		state, reason   string
		cancelRequested bool
		failed          bool
	}{
		{"running", "", false, false},
		{"failed", "build_failed", false, true},
		{"cancelled", "build_cancelled", true, false},
	} {
		task := prebuildTask{job: jobRow}
		applyRemoteStatus(&task, buildJobStatus{State: tc.state, Message: "remote " + tc.state})
		if task.output.Message != "remote "+tc.state || task.failed != tc.failed || task.output.CancelRequested != tc.cancelRequested {
			t.Fatalf("%s task = %+v failed=%v", tc.state, task.output, task.failed)
		}
		if _, reason := checkpointLedgerTransition(env, true, task); reason != tc.reason {
			t.Fatalf("%s ledger reason = %q, want %q", tc.state, reason, tc.reason)
		}
	}
	task := prebuildTask{job: jobRow, output: prebuildJobOutput{CancelRequested: true}}
	applyRemoteStatus(&task, buildJobStatus{State: "running"})
	if !task.output.CancelRequested {
		t.Fatal("a running status must not clear an earlier cancellation request")
	}
}
