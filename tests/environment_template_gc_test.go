//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverdatabasesql"
	"github.com/superduck-ai/open-managed-agents/internal/api"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
)

const (
	gcCubeKey        = "cube-key-secret"
	gcCustomBase     = "tpl-base-custom"
	gcHoldCPU        = 1002
	gcErrorCPU       = 1001
	gcPollTimeout    = 90 * time.Second
	gcSweepQueueKind = "environment_template_gc_sweep"
)

type fakeCube struct {
	mu        sync.Mutex
	run       string
	next      int
	held      map[string]bool
	failed    map[string]bool
	scripts   map[string][]int
	deletes   []string
	authority []string
	server    *httptest.Server
}

func newFakeCube(t *testing.T) *fakeCube {
	t.Helper()
	cube := &fakeCube{run: strconv.FormatInt(time.Now().UnixNano(), 36), held: map[string]bool{}, failed: map[string]bool{}, scripts: map[string][]int{}}
	cube.server = httptest.NewTLSServer(http.HandlerFunc(cube.serve))
	t.Cleanup(cube.server.Close)
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	roots.AddCert(cube.server.Certificate())
	previous := http.DefaultTransport
	transport := previous.(*http.Transport).Clone()
	transport.TLSClientConfig = cube.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.RootCAs = roots
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	return cube
}

func (c *fakeCube) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authority = append(c.authority, r.Header.Get("Authorization"))
	path := strings.TrimPrefix(r.URL.Path, "/templates")
	switch {
	case r.Method == http.MethodPost && path == "":
		var payload struct {
			CPU int `json:"cpu"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		c.next++
		id := fmt.Sprintf("tpl-%d-%s-%d", payload.CPU, c.run, c.next)
		c.held[id] = payload.CPU == gcHoldCPU
		c.failed[id] = payload.CPU == gcErrorCPU
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"templateID": id, "jobID": "job-" + id})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/status"):
		id := strings.Split(strings.TrimPrefix(path, "/"), "/")[0]
		status := "ready"
		if c.held[id] {
			status = "building"
		} else if c.failed[id] {
			status = "error"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
	case r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, "/")
		c.deletes = append(c.deletes, id+"?"+r.URL.RawQuery)
		status := http.StatusNoContent
		if script := c.scripts[id]; len(script) > 0 {
			status, c.scripts[id] = script[0], script[1:]
		} else if c.held[id] {
			status = http.StatusConflict
		}
		w.WriteHeader(status)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (c *fakeCube) release(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[id] = false
}

func (c *fakeCube) script(id string, statuses ...int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scripts[id] = statuses
}

func (c *fakeCube) deleteCount(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, call := range c.deletes {
		if call == id+"?sync=true" {
			count++
		} else if strings.HasPrefix(call, id+"?") {
			panic("unexpected DELETE query " + call)
		}
	}
	return count
}

func (c *fakeCube) totalDeletes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.deletes)
}

type gcLogRecord struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

type gcLogCapture struct {
	mu      sync.Mutex
	records []gcLogRecord
}

type gcLogHandler struct{ capture *gcLogCapture }

func (h gcLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h gcLogHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h gcLogHandler) WithGroup(string) slog.Handler            { return h }
func (h gcLogHandler) Handle(_ context.Context, record slog.Record) error {
	attrs := map[string]string{}
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.String()
		return true
	})
	h.capture.mu.Lock()
	h.capture.records = append(h.capture.records, gcLogRecord{record.Level, record.Message, attrs})
	h.capture.mu.Unlock()
	return nil
}

func (c *gcLogCapture) find(message, templateID string) (gcLogRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.records) - 1; i >= 0; i-- {
		record := c.records[i]
		if record.message == message && (templateID == "" || record.attrs["template_id"] == templateID) {
			return record, true
		}
	}
	return gcLogRecord{}, false
}

func (c *gcLogCapture) count(message string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, record := range c.records {
		if record.message == message {
			total++
		}
	}
	return total
}

func (c *gcLogCapture) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out strings.Builder
	for _, record := range c.records {
		fmt.Fprintf(&out, "%s %s %v\n", record.level, record.message, record.attrs)
	}
	return out.String()
}

type templateGCFixture struct {
	app       *testApp
	cube      *fakeCube
	cfg       config.Config
	prebuilds *environments.Prebuilds
	logs      *gcLogCapture
	client    *river.Client[*sql.Tx]
	gc        *environments.TemplateGC
	stop      func()
}

type gcSweepTrigger struct{}

func (gcSweepTrigger) Kind() string { return gcSweepQueueKind }
func (gcSweepTrigger) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: environments.TemplateGCQueue}
}

func newTemplateGCFixture(t *testing.T) *templateGCFixture {
	t.Helper()
	cube := newFakeCube(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.E2B.APIURL = cube.server.URL
	cfg.E2B.APIKey = gcCubeKey
	cfg.E2B.Template = gcCustomBase
	cfg.EnvironmentPrebuilds.Enabled = true
	cfg.EnvironmentPrebuilds.Timeout = 10 * time.Minute
	cfg.EnvironmentPrebuilds.Image.BaseImage = "registry.example.com/team/base:1"
	cfg.EnvironmentPrebuilds.Template.MaxResources.CPU = 8000
	app := newTestAppWithStore(t, &cfg, newFakeStore("template-gc-bucket"))
	t.Cleanup(app.close)
	if _, err := app.pool.Exec(context.Background(), `DELETE FROM environment_prebuild_templates`); err != nil {
		t.Fatal(err)
	}
	f := &templateGCFixture{app: app, cube: cube, cfg: cfg, logs: &gcLogCapture{},
		prebuilds: environments.NewPrebuilds(app.db, cfg, slog.New(slog.DiscardHandler))}
	server := httptest.NewServer(api.NewServer(api.ServerDeps{
		Config: cfg, DB: app.db, Deployments: app.deployments, ObjectStore: app.store,
		PlatformStore: app.sessions, CodeSessionCredentials: app.credentials,
		SandboxTimeoutExtender: app.sandboxTimeouts, WorkerEventBroker: app.workerEvents,
		FilestoreCredentials: app.filestoreCredentials, VaultSecrets: app.vaultSecrets, Prebuilds: f.prebuilds,
	}))
	t.Cleanup(server.Close)
	app.baseURL, app.client = server.URL, server.Client()
	return f
}

func (f *templateGCFixture) start(t *testing.T, settings config.TemplateGCConfig) {
	t.Helper()
	if f.stop != nil {
		f.stop()
	}
	cfg := f.cfg
	cfg.EnvironmentPrebuilds.TemplateGC = settings
	f.gc = environments.NewTemplateGC(f.app.db, cfg, slog.New(gcLogHandler{f.logs}))
	workers := river.NewWorkers()
	f.prebuilds.Register(workers)
	f.gc.Register(workers)
	client, err := river.NewClient(riverdatabasesql.NewWithPgxListener(f.app.db.SQLDB(), f.app.db.ListenerPool()), &river.Config{
		Schema:  "public",
		Workers: workers,
		Queues: map[string]river.QueueConfig{
			environments.PrebuildQueue:   {MaxWorkers: 8, FetchPollInterval: 100 * time.Millisecond},
			environments.TemplateGCQueue: {MaxWorkers: 2, FetchPollInterval: 100 * time.Millisecond},
		},
		Logger:              slog.New(slog.DiscardHandler),
		JobTimeout:          2 * time.Minute,
		SoftStopTimeout:     5 * time.Second,
		DurablePeriodicJobs: river.DurablePeriodicJobsConfig{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.prebuilds.Configure(client)
	ctx, cancel := context.WithCancel(context.Background())
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	f.client = client
	f.stop = func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = client.Stop(stopCtx)
		cancel()
		f.stop = nil
	}
	t.Cleanup(func() {
		if f.stop != nil {
			f.stop()
		}
	})
	assertRiverListenerConnected(t, f.app)
}

func (f *templateGCFixture) oldReplica() string {
	return "tpl-old-replica-" + f.cube.run
}

func (f *templateGCFixture) serveWith(t *testing.T, cfg config.Config, prebuilds *environments.Prebuilds) func() {
	t.Helper()
	app := f.app
	server := httptest.NewServer(api.NewServer(api.ServerDeps{
		Config: cfg, DB: app.db, Deployments: app.deployments, ObjectStore: app.store,
		PlatformStore: app.sessions, CodeSessionCredentials: app.credentials,
		SandboxTimeoutExtender: app.sandboxTimeouts, WorkerEventBroker: app.workerEvents,
		FilestoreCredentials: app.filestoreCredentials, VaultSecrets: app.vaultSecrets, Prebuilds: prebuilds,
	}))
	previousURL, previousClient := app.baseURL, app.client
	app.baseURL, app.client = server.URL, server.Client()
	return func() {
		app.baseURL, app.client = previousURL, previousClient
		server.Close()
	}
}

func (f *templateGCFixture) buildJobID(t *testing.T, externalID string) int64 {
	t.Helper()
	var id int64
	if err := f.app.pool.QueryRow(context.Background(), `SELECT build_job_id FROM environments WHERE external_id = $1`, externalID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *templateGCFixture) probeJob(t *testing.T, state string) int64 {
	t.Helper()
	var id int64
	err := f.app.pool.QueryRow(context.Background(), `
		INSERT INTO river_job (args, kind, max_attempts, queue, state, scheduled_at, finalized_at)
		VALUES ('{}', 'environment_template_gc_probe', 1, 'environment_template_gc_probe', $1::river_job_state, NOW() + interval '1 day',
			CASE WHEN $1 IN ('cancelled', 'completed', 'discarded') THEN NOW() END)
		RETURNING id`, state).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.app.pool.Exec(context.Background(), `DELETE FROM river_job WHERE id = $1`, id) })
	return id
}

func activeGC() config.TemplateGCConfig {
	return config.TemplateGCConfig{Enabled: true, RetentionPeriod: time.Second, RetryBaseBackoff: time.Second, RetryMaxBackoff: time.Minute, BatchSize: 50}
}

func (f *templateGCFixture) sweep(t *testing.T) {
	t.Helper()
	before := f.sweepCount(t)
	if _, err := f.client.Insert(context.Background(), gcSweepTrigger{}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, "sweep completed", func() bool { return f.sweepCount(t) > before })
	eventually(t, 30*time.Second, "delete jobs drained", func() bool {
		var pending int
		if err := f.app.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM river_job WHERE kind = 'environment_template_delete' AND state IN ('available','running','scheduled','retryable','pending')`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		return pending == 0
	})
}

func (f *templateGCFixture) sweepCount(t *testing.T) int {
	t.Helper()
	var count int
	if err := f.app.pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM river_job WHERE kind = $1 AND state = 'completed'`, gcSweepQueueKind).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func eventually(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type ledgerRow struct {
	uuid, environmentUUID, apiURL, state, reason, lastError string
	attempts                                                int
	status                                                  sql.NullInt64
	nextAttemptAt                                           sql.NullTime
}

func (f *templateGCFixture) ledger(t *testing.T, templateID string) (ledgerRow, bool) {
	t.Helper()
	var row ledgerRow
	err := f.app.pool.QueryRow(context.Background(), `
		SELECT uuid::text, environment_uuid::text, api_url, state, unreferenced_reason, last_error, attempt_count, last_http_status, next_attempt_at
		FROM environment_prebuild_templates WHERE template_id = $1`, templateID).
		Scan(&row.uuid, &row.environmentUUID, &row.apiURL, &row.state, &row.reason, &row.lastError, &row.attempts, &row.status, &row.nextAttemptAt)
	if err != nil {
		return row, false
	}
	return row, true
}

func (f *templateGCFixture) mustLedger(t *testing.T, templateID string) ledgerRow {
	t.Helper()
	row, ok := f.ledger(t, templateID)
	if !ok {
		t.Fatalf("ledger row for %s missing", templateID)
	}
	return row
}

func (f *templateGCFixture) waitLedger(t *testing.T, templateID, state, reason string) ledgerRow {
	t.Helper()
	var row ledgerRow
	eventually(t, gcPollTimeout, templateID+" "+state+"/"+reason, func() bool {
		current, ok := f.ledger(t, templateID)
		row = current
		return ok && current.state == state && (reason == "" || current.reason == reason)
	})
	return row
}

func (f *templateGCFixture) environmentUUID(t *testing.T, externalID string) string {
	t.Helper()
	var id string
	if err := f.app.pool.QueryRow(context.Background(), `SELECT uuid::text FROM environments WHERE external_id = $1`, externalID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *templateGCFixture) templateFor(t *testing.T, externalID string, exclude ...string) string {
	t.Helper()
	envUUID := f.environmentUUID(t, externalID)
	var id string
	eventually(t, gcPollTimeout, "template submitted for "+externalID, func() bool {
		rows, err := f.app.pool.Query(context.Background(), `SELECT template_id FROM environment_prebuild_templates WHERE environment_uuid = $1 ORDER BY created_at DESC, id DESC`, envUUID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var candidate string
			if err := rows.Scan(&candidate); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(exclude, candidate) {
				id = candidate
				return true
			}
		}
		return false
	})
	return id
}

func (f *templateGCFixture) resolvedTemplate(t *testing.T, externalID string) string {
	t.Helper()
	var template string
	if err := f.app.pool.QueryRow(context.Background(), `SELECT resolved_template FROM environments WHERE external_id = $1`, externalID).Scan(&template); err != nil {
		t.Fatal(err)
	}
	return template
}

func (f *templateGCFixture) waitResolved(t *testing.T, externalID, templateID string) {
	t.Helper()
	eventually(t, gcPollTimeout, externalID+" resolved to "+templateID, func() bool { return f.resolvedTemplate(t, externalID) == templateID })
}

func (f *templateGCFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.app.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func (f *templateGCFixture) makeDue(t *testing.T, templateIDs ...string) {
	t.Helper()
	for _, templateID := range templateIDs {
		f.exec(t, `UPDATE environment_prebuild_templates SET unreferenced_at = NOW() - interval '1 hour', next_attempt_at = CASE WHEN next_attempt_at IS NULL THEN NULL ELSE NOW() - interval '1 second' END WHERE template_id = $1`, templateID)
	}
}

func gcEnvironmentConfig(cpu int) string {
	return `{"name":"gc-` + strconv.Itoa(cpu) + `-` + strconv.FormatInt(time.Now().UnixNano(), 36) + `","config":{"type":"cloud","resources":{"cpu":` + strconv.Itoa(cpu) + `}}}`
}

type prebuildState struct {
	Build *struct {
		State    string `json:"state"`
		CanStart bool   `json:"can_start"`
	} `json:"build"`
}

func (f *templateGCFixture) prebuild(t *testing.T, externalID string) prebuildState {
	t.Helper()
	resp := doEnvironmentRequest(t, f.app, http.MethodGet, "/v1/environments/"+externalID+"/prebuild?beta=true", nil, defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("prebuild status = %d: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var state prebuildState
	decodeJSON(t, resp.Body, &state)
	return state
}

func (f *templateGCFixture) retrieve(t *testing.T, externalID string) environmentAPIResponse {
	t.Helper()
	resp := doEnvironmentRequest(t, f.app, http.MethodGet, "/v1/environments/"+externalID+"?beta=true", nil, defaultTestKey, true)
	defer resp.Body.Close()
	var env environmentAPIResponse
	decodeJSON(t, resp.Body, &env)
	return env
}

func (f *templateGCFixture) buildReady(t *testing.T, cpu int) (environmentAPIResponse, string) {
	t.Helper()
	env := createEnvironment(t, f.app, gcEnvironmentConfig(cpu))
	template := f.templateFor(t, env.ID)
	f.waitResolved(t, env.ID, template)
	f.waitLedger(t, template, "active", "")
	return env, template
}

func (f *templateGCFixture) pendingRow(t *testing.T, templateID, apiURL string) {
	t.Helper()
	f.exec(t, `INSERT INTO environment_prebuild_templates (organization_uuid, workspace_uuid, environment_uuid, api_url, template_id, state, unreferenced_reason, unreferenced_at)
		SELECT organization_uuid, workspace_uuid, uuid, $2, $1, 'pending_delete', 'superseded', NOW() - interval '1 hour' FROM environments ORDER BY created_at LIMIT 1`, templateID, apiURL)
}

func TestEnvironmentTemplateGCBlackBox(t *testing.T) {
	f := newTemplateGCFixture(t)

	t.Run("disabled gc records ownership but never deletes", func(t *testing.T) {
		f.start(t, config.TemplateGCConfig{RetentionPeriod: time.Second, RetryBaseBackoff: time.Second, RetryMaxBackoff: time.Second, BatchSize: 20, DryRun: true})
		env, first := f.buildReady(t, 1100)
		updateEnvironment(t, f.app, env.ID, `{"config":{"resources":{"cpu":1101}}}`, http.StatusOK)
		second := f.templateFor(t, env.ID, first)
		f.waitResolved(t, env.ID, second)
		f.waitLedger(t, first, "pending_delete", "superseded")
		f.makeDue(t, first)
		f.sweep(t)
		if f.cube.totalDeletes() != 0 || f.mustLedger(t, first).state != "pending_delete" {
			t.Fatalf("disabled gc deleted: %d %+v", f.cube.totalDeletes(), f.mustLedger(t, first))
		}
		if _, ok := f.logs.find("environment template gc candidates", ""); ok {
			t.Fatal("disabled gc emitted a dry-run summary")
		}
	})

	t.Run("dry run logs candidates without mutations", func(t *testing.T) {
		f.start(t, config.TemplateGCConfig{Enabled: true, DryRun: true, RetentionPeriod: time.Second, RetryBaseBackoff: time.Second, RetryMaxBackoff: time.Second, BatchSize: 20})
		env, template := f.buildReady(t, 1200)
		archiveEnvironment(t, f.app, env.ID)
		f.waitLedger(t, template, "pending_delete", "environment_archived")
		f.makeDue(t, template)
		var before string
		if err := f.app.pool.QueryRow(context.Background(), `SELECT string_agg(template_id || state || COALESCE(next_attempt_at::text,'') || attempt_count, ',' ORDER BY template_id) FROM environment_prebuild_templates`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		f.sweep(t)
		var after string
		if err := f.app.pool.QueryRow(context.Background(), `SELECT string_agg(template_id || state || COALESCE(next_attempt_at::text,'') || attempt_count, ',' ORDER BY template_id) FROM environment_prebuild_templates`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		record, ok := f.logs.find("environment template gc candidates", "")
		if !ok || record.level != slog.LevelInfo || record.attrs["candidate_count"] == "0" || !strings.Contains(record.attrs["sample_template_ids"], template) {
			t.Fatalf("dry-run summary = %+v %v\n%s", record, ok, f.logs.all())
		}
		if f.cube.totalDeletes() != 0 || before != after || f.resolvedTemplate(t, env.ID) != template {
			t.Fatalf("dry run mutated: deletes=%d before=%s after=%s resolved=%s", f.cube.totalDeletes(), before, after, f.resolvedTemplate(t, env.ID))
		}
	})

	f.start(t, activeGC())

	t.Run("path 1 superseded template is deleted after rebuild binds", func(t *testing.T) {
		env, first := f.buildReady(t, 1300)
		updateEnvironment(t, f.app, env.ID, `{"config":{"resources":{"cpu":1301}}}`, http.StatusOK)
		if row := f.mustLedger(t, first); row.state != "active" {
			t.Fatalf("previous template left active state during rebuild: %+v", row)
		}
		second := f.templateFor(t, env.ID, first)
		f.waitResolved(t, env.ID, second)
		f.waitLedger(t, first, "pending_delete", "superseded")
		f.makeDue(t, first)
		f.sweep(t)
		f.waitLedger(t, first, "deleted", "")
		if f.cube.deleteCount(first) != 1 || f.cube.deleteCount(second) != 0 || f.mustLedger(t, second).state != "active" {
			t.Fatalf("deletes first=%d second=%d", f.cube.deleteCount(first), f.cube.deleteCount(second))
		}
		if record, ok := f.logs.find("environment template reclaimed", first); !ok || record.level != slog.LevelInfo || record.attrs["outcome"] != "deleted" {
			t.Fatalf("reclaimed log = %+v %v", record, ok)
		}
	})

	t.Run("path 2 cleared spec unbinds and deletes", func(t *testing.T) {
		env, template := f.buildReady(t, 1400)
		updateEnvironment(t, f.app, env.ID, `{"config":null}`, http.StatusOK)
		f.waitLedger(t, template, "pending_delete", "spec_unbound")
		if resolved := f.resolvedTemplate(t, env.ID); resolved != gcCustomBase {
			t.Fatalf("cleared env resolved template = %q", resolved)
		}
		f.makeDue(t, template)
		f.sweep(t)
		f.waitLedger(t, template, "deleted", "")
	})

	t.Run("path 3 archived env unbinds with fence and late build is cancelled", func(t *testing.T) {
		env, template := f.buildReady(t, 1500)
		archived := archiveEnvironment(t, f.app, env.ID)
		f.waitLedger(t, template, "pending_delete", "environment_archived")
		f.makeDue(t, template)
		f.sweep(t)
		fenced := f.mustLedger(t, template)
		if fenced.state != "pending_delete" || !fenced.nextAttemptAt.Valid || time.Until(fenced.nextAttemptAt.Time) < 4*time.Minute || f.cube.deleteCount(template) != 0 {
			t.Fatalf("archived unbind fence = %+v deletes=%d", fenced, f.cube.deleteCount(template))
		}
		state := f.prebuild(t, env.ID)
		if state.Build == nil || state.Build.State != "idle" || state.Build.CanStart {
			t.Fatalf("archived prebuild after unbind = %+v", state.Build)
		}
		if after := f.retrieve(t, env.ID); after.UpdatedAt != archived.UpdatedAt {
			t.Fatalf("unbind changed updated_at %s -> %s", archived.UpdatedAt, after.UpdatedAt)
		}
		f.exec(t, `UPDATE environment_prebuild_templates SET next_attempt_at = NOW() - interval '1 second' WHERE template_id = $1`, template)
		f.sweep(t)
		f.waitLedger(t, template, "deleted", "")

		late := createEnvironment(t, f.app, gcEnvironmentConfig(gcHoldCPU))
		held := f.templateFor(t, late.ID)
		f.waitLedger(t, held, "building", "")
		archiveEnvironment(t, f.app, late.ID)
		f.waitLedger(t, held, "pending_delete", "environment_archived")
		f.cube.release(held)
		eventually(t, gcPollTimeout, "late build cancelled", func() bool {
			state := f.prebuild(t, late.ID)
			return state.Build != nil && state.Build.State == "cancelled"
		})
		if resolved := f.resolvedTemplate(t, late.ID); resolved == held {
			t.Fatal("late build bound to an archived environment")
		}
		f.makeDue(t, held)
		f.sweep(t)
		f.waitLedger(t, held, "deleted", "")
	})

	t.Run("path 4 deleted environment template is deleted", func(t *testing.T) {
		env, template := f.buildReady(t, 1600)
		deleteEnvironment(t, f.app, env.ID)
		f.waitLedger(t, template, "pending_delete", "environment_deleted")
		f.makeDue(t, template)
		f.sweep(t)
		f.waitLedger(t, template, "deleted", "")
		if f.cube.deleteCount(template) != 1 {
			t.Fatalf("deleted env template deletes = %d", f.cube.deleteCount(template))
		}
	})

	t.Run("path 5 superseded template-stage build retries 409 until cube finishes", func(t *testing.T) {
		env := createEnvironment(t, f.app, gcEnvironmentConfig(gcHoldCPU))
		held := f.templateFor(t, env.ID)
		f.waitLedger(t, held, "building", "")
		updateEnvironment(t, f.app, env.ID, `{"config":{"resources":{"cpu":1701}}}`, http.StatusOK)
		f.waitLedger(t, held, "pending_delete", "build_superseded")
		replacement := f.templateFor(t, env.ID, held)
		f.waitResolved(t, env.ID, replacement)
		f.makeDue(t, held)
		f.sweep(t)
		deferred := f.waitLedger(t, held, "pending_delete", "")
		if f.cube.deleteCount(held) != 1 || deferred.status.Int64 != 409 || deferred.lastError != "provider returned HTTP 409" {
			t.Fatalf("held delete = %+v calls=%d", deferred, f.cube.deleteCount(held))
		}
		f.cube.release(held)
		f.makeDue(t, held)
		f.sweep(t)
		f.waitLedger(t, held, "deleted", "")
	})

	t.Run("path 6 failed and uncertain builds are reclaimed", func(t *testing.T) {
		failed := createEnvironment(t, f.app, gcEnvironmentConfig(gcErrorCPU))
		failedTemplate := f.templateFor(t, failed.ID)
		f.waitLedger(t, failedTemplate, "pending_delete", "build_failed")
		uncertain := createEnvironment(t, f.app, gcEnvironmentConfig(gcHoldCPU))
		uncertainTemplate := f.templateFor(t, uncertain.ID)
		f.waitLedger(t, uncertainTemplate, "building", "")
		f.exec(t, `UPDATE river_job SET created_at = NOW() - interval '1 hour' WHERE kind = 'environment_prebuild' AND args->>'environment_uuid' = $1`, f.environmentUUID(t, uncertain.ID))
		f.waitLedger(t, uncertainTemplate, "pending_delete", "build_uncertain")
		f.cube.release(uncertainTemplate)
		f.makeDue(t, failedTemplate, uncertainTemplate)
		f.sweep(t)
		f.waitLedger(t, failedTemplate, "deleted", "")
		f.waitLedger(t, uncertainTemplate, "deleted", "")
	})

	t.Run("provider outcomes", func(t *testing.T) {
		cases := []struct {
			id      string
			script  []int
			state   string
			status  int64
			message string
			level   slog.Level
			sweeps  int
		}{
			{"tpl-outcome-409", []int{409, 409, 409, 204}, "deleted", 204, "environment template reclaimed", slog.LevelInfo, 4},
			{"tpl-outcome-404", []int{404}, "deleted", 404, "environment template absent on provider", slog.LevelWarn, 1},
			{"tpl-outcome-500", []int{500, 503, 204}, "deleted", 204, "environment template reclaimed", slog.LevelInfo, 3},
			{"tpl-outcome-401", []int{401}, "pending_delete", 401, "environment template reclamation provider auth error", slog.LevelError, 1},
			{"tpl-outcome-403", []int{403}, "pending_delete", 403, "environment template reclamation provider auth error", slog.LevelError, 1},
			{"tpl-outcome-400", []int{400}, "failed", 400, "environment template reclamation permanently failed", slog.LevelError, 1},
			{"tpl-outcome-405", []int{405}, "failed", 405, "environment template reclamation permanently failed", slog.LevelError, 1},
			{"tpl-outcome-501", []int{501}, "failed", 501, "environment template reclamation permanently failed", slog.LevelError, 1},
		}
		for _, tc := range cases {
			f.pendingRow(t, tc.id, f.cube.server.URL)
			f.cube.script(tc.id, tc.script...)
		}
		for round := range 4 {
			for _, tc := range cases {
				if round < tc.sweeps {
					f.makeDue(t, tc.id)
				}
			}
			f.sweep(t)
		}
		for _, tc := range cases {
			row := f.mustLedger(t, tc.id)
			if row.state != tc.state || row.status.Int64 != tc.status || f.cube.deleteCount(tc.id) != tc.sweeps {
				t.Fatalf("%s = %+v calls=%d", tc.id, row, f.cube.deleteCount(tc.id))
			}
			record, ok := f.logs.find(tc.message, tc.id)
			if !ok || record.level != tc.level {
				t.Fatalf("%s log = %+v %v", tc.id, record, ok)
			}
		}
		auth := f.mustLedger(t, "tpl-outcome-401")
		if !auth.nextAttemptAt.Valid || time.Until(auth.nextAttemptAt.Time) < 30*time.Second {
			t.Fatalf("auth failure did not use slow backoff: %+v", auth)
		}
		if record, _ := f.logs.find("environment template reclamation deferred", "tpl-outcome-409"); record.attrs["outcome"] != "deferred_conflict" {
			t.Fatalf("409 deferral log = %+v", record)
		}
		if strings.Contains(f.logs.all(), gcCubeKey) {
			t.Fatal("logs leaked the CubeSandbox API key")
		}
		f.makeDue(t, "tpl-outcome-400")
		f.sweep(t)
		if f.cube.deleteCount("tpl-outcome-400") != 1 {
			t.Fatal("terminal failure was retried")
		}
	})

	t.Run("local blocking sandbox guard", func(t *testing.T) {
		env, _ := f.buildReady(t, 1800)
		envUUID := f.environmentUUID(t, env.ID)
		liveWork, doneWork := "work_gc_live_"+f.cube.run, "work_gc_done_"+f.cube.run
		liveTemplate, staleTemplate := "tpl-guard-live-"+f.cube.run, "tpl-guard-stale-"+f.cube.run
		f.pendingRow(t, liveTemplate, f.cube.server.URL)
		f.pendingRow(t, staleTemplate, f.cube.server.URL)
		f.exec(t, `INSERT INTO environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state)
			SELECT gen_random_uuid(), $2, organization_uuid, workspace_uuid, uuid, external_id, gen_random_uuid(), 'active' FROM environments WHERE uuid = $1`, envUUID, liveWork)
		f.exec(t, `INSERT INTO environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state)
			SELECT gen_random_uuid(), $2, organization_uuid, workspace_uuid, uuid, external_id, gen_random_uuid(), 'stopped' FROM environments WHERE uuid = $1`, envUUID, doneWork)
		for _, sandbox := range []struct{ id, work, template string }{{"envsbx_gc_live_" + f.cube.run, liveWork, liveTemplate}, {"envsbx_gc_stale_" + f.cube.run, doneWork, staleTemplate}} {
			f.exec(t, `INSERT INTO environment_sandboxes (external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, work_external_id, provider, template, state, created_at)
				SELECT $1, w.organization_uuid, w.workspace_uuid, w.environment_uuid, w.environment_external_id, w.uuid, w.external_id, 'e2b', $3, 'running', NOW() - interval '1 hour'
				FROM environment_work w WHERE w.external_id = $2`, sandbox.id, sandbox.work, sandbox.template)
		}
		f.sweep(t)
		f.waitLedger(t, staleTemplate, "deleted", "")
		if f.cube.deleteCount(liveTemplate) != 0 || f.mustLedger(t, liveTemplate).state != "pending_delete" {
			t.Fatalf("live sandbox template was deleted: %+v", f.mustLedger(t, liveTemplate))
		}
		f.exec(t, `UPDATE environment_work SET state = 'stopped' WHERE external_id = $1`, liveWork)
		f.makeDue(t, liveTemplate)
		f.sweep(t)
		f.waitLedger(t, liveTemplate, "deleted", "")
	})

	t.Run("protected templates are never sent to cube", func(t *testing.T) {
		for _, id := range []string{"managed-agent-sandbox", gcCustomBase, "snap-gc", "alias-gc"} {
			f.pendingRow(t, id, f.cube.server.URL)
		}
		f.sweep(t)
		for _, id := range []string{"managed-agent-sandbox", gcCustomBase, "snap-gc", "alias-gc"} {
			if row := f.mustLedger(t, id); row.state != "failed" || row.lastError != "protected or invalid template id" || f.cube.deleteCount(id) != 0 {
				t.Fatalf("protected %s = %+v calls=%d", id, row, f.cube.deleteCount(id))
			}
		}
	})

	t.Run("crash recovery reclaims an expired deleting lease", func(t *testing.T) {
		f.pendingRow(t, "tpl-crash", f.cube.server.URL)
		f.exec(t, `UPDATE environment_prebuild_templates SET state = 'deleting', attempt_count = 1, next_attempt_at = NOW() - interval '1 second' WHERE template_id = 'tpl-crash'`)
		f.pendingRow(t, "tpl-leased", f.cube.server.URL)
		f.exec(t, `UPDATE environment_prebuild_templates SET state = 'deleting', attempt_count = 1, next_attempt_at = NOW() + interval '5 minutes' WHERE template_id = 'tpl-leased'`)
		f.sweep(t)
		if row := f.waitLedger(t, "tpl-crash", "deleted", ""); row.attempts != 2 {
			t.Fatalf("crash recovery attempts = %d", row.attempts)
		}
		if f.cube.deleteCount("tpl-leased") != 0 || f.mustLedger(t, "tpl-leased").state != "deleting" {
			t.Fatal("unexpired lease was reclaimed")
		}
	})

	t.Run("rolling window drift converges", func(t *testing.T) {
		env, tracked := f.buildReady(t, 1900)
		f.exec(t, `UPDATE environments SET resolved_template = $2, updated_at = NOW() WHERE external_id = $1`, env.ID, f.oldReplica())
		f.sweep(t)
		if row := f.mustLedger(t, tracked); row.state != "pending_delete" || row.reason != "unbound_orphaned" {
			t.Fatalf("active orphan = %+v", row)
		}
		if row := f.mustLedger(t, f.oldReplica()); row.state != "active" || row.apiURL != "" {
			t.Fatalf("adopted untracked = %+v", row)
		}
		f.exec(t, `DELETE FROM environment_prebuild_templates WHERE template_id = $1`, f.oldReplica())
		updateEnvironment(t, f.app, env.ID, `{"config":null}`, http.StatusOK)
		if row := f.mustLedger(t, f.oldReplica()); row.state != "pending_delete" || row.reason != "spec_unbound" || row.apiURL != "" {
			t.Fatalf("path 2 fallback = %+v", row)
		}
		f.makeDue(t, f.oldReplica())
		f.sweep(t)
		if f.cube.deleteCount(f.oldReplica()) != 0 {
			t.Fatal("legacy row deleted without adopt_legacy_templates")
		}

		rebuild, first := f.buildReady(t, 1950)
		f.exec(t, `DELETE FROM environment_prebuild_templates WHERE template_id = $1`, first)
		updateEnvironment(t, f.app, rebuild.ID, `{"config":{"resources":{"cpu":1951}}}`, http.StatusOK)
		second := f.templateFor(t, rebuild.ID, first)
		f.waitResolved(t, rebuild.ID, second)
		if row := f.waitLedger(t, first, "pending_delete", "superseded"); row.apiURL != "" {
			t.Fatalf("path 1 fallback = %+v", row)
		}
	})

	t.Run("aged backlog warns only for eligible endpoints", func(t *testing.T) {
		legacy, other, eligible := "tpl-aged-legacy-"+f.cube.run, "tpl-aged-other-"+f.cube.run, "tpl-aged-eligible-"+f.cube.run
		f.pendingRow(t, legacy, "")
		f.pendingRow(t, other, "https://other.example")
		f.exec(t, `UPDATE environment_prebuild_templates SET unreferenced_at = NOW() - interval '8 days' WHERE template_id IN ($1, $2)`, legacy, other)
		before := f.logs.count("environment template gc aged backlog")
		f.sweep(t)
		if after := f.logs.count("environment template gc aged backlog"); after != before {
			t.Fatalf("ineligible aged rows warned: %d -> %d\n%s", before, after, f.logs.all())
		}
		f.pendingRow(t, eligible, f.cube.server.URL)
		f.cube.script(eligible, 409, 409, 409, 409)
		f.exec(t, `UPDATE environment_prebuild_templates SET unreferenced_at = NOW() - interval '8 days' WHERE template_id = $1`, eligible)
		f.sweep(t)
		record, ok := f.logs.find("environment template gc aged backlog", "")
		if !ok || f.logs.count("environment template gc aged backlog") != before+1 || record.level != slog.LevelWarn || record.attrs["aged_count"] != "1" {
			t.Fatalf("eligible aged warning = %+v %v\n%s", record, ok, f.logs.all())
		}
		if deferred, ok := f.logs.find("environment template reclamation deferred", eligible); !ok || deferred.level != slog.LevelWarn {
			t.Fatalf("aged 409 deferral = %+v %v", deferred, ok)
		}
		f.cube.script(eligible)
		f.makeDue(t, eligible)
		f.sweep(t)
		f.waitLedger(t, eligible, "deleted", "")
	})

	t.Run("stale building rows follow river job state", func(t *testing.T) {
		cases := []struct {
			state, want string
			job         func() int64
		}{
			{"scheduled", "building", func() int64 { return f.probeJob(t, "scheduled") }},
			{"discarded", "pending_delete", func() int64 { return f.probeJob(t, "discarded") }},
			{"purged", "pending_delete", func() int64 { return f.probeJob(t, "completed") + 1000000000 }},
		}
		templates := make([]string, len(cases))
		for i, tc := range cases {
			env := createEnvironment(t, f.app, `{"name":"gc-stale-`+tc.state+`-`+f.cube.run+`"}`)
			job := tc.job()
			templates[i] = "tpl-stale-" + tc.state + "-" + f.cube.run
			f.exec(t, `UPDATE environments SET build_job_id = $2 WHERE external_id = $1`, env.ID, job)
			f.exec(t, `INSERT INTO environment_prebuild_templates (organization_uuid, workspace_uuid, environment_uuid, build_job_id, api_url, template_id, state, created_at)
				SELECT organization_uuid, workspace_uuid, uuid, $2, $3, $4, 'building', NOW() - interval '3 hours' FROM environments WHERE external_id = $1`,
				env.ID, job, f.cube.server.URL, templates[i])
		}
		f.sweep(t)
		for i, tc := range cases {
			row := f.mustLedger(t, templates[i])
			if row.state != tc.want || (tc.want == "pending_delete" && row.reason != "build_orphaned") {
				t.Fatalf("%s stale row = %+v", tc.state, row)
			}
		}
		if record, ok := f.logs.find("environment template gc reconciled", ""); !ok || record.attrs["orphaned_building_count"] == "0" {
			t.Fatalf("reconciled log = %+v %v", record, ok)
		}
		f.makeDue(t, templates[1], templates[2])
		f.sweep(t)
		f.waitLedger(t, templates[1], "deleted", "")
		f.waitLedger(t, templates[2], "deleted", "")
		if f.cube.deleteCount(templates[0]) != 0 {
			t.Fatal("building row with an active River job was deleted")
		}
	})

	t.Run("explicit retry releases the previous building row", func(t *testing.T) {
		env := createEnvironment(t, f.app, gcEnvironmentConfig(gcHoldCPU))
		held := f.templateFor(t, env.ID)
		f.waitLedger(t, held, "building", "")
		job := f.buildJobID(t, env.ID)
		eventually(t, gcPollTimeout, "held job cancelled without a checkpoint", func() bool {
			row, err := f.client.JobCancel(context.Background(), job)
			if err != nil {
				t.Fatal(err)
			}
			return row.State == "cancelled"
		})
		if row := f.mustLedger(t, held); row.state != "building" {
			t.Fatalf("cancelled job already released its row: %+v", row)
		}
		resp := doEnvironmentRequest(t, f.app, http.MethodPost, "/v1/environments/"+env.ID+"/prebuild?beta=true", nil, defaultTestKey, true)
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("retry status = %d", resp.StatusCode)
		}
		f.waitLedger(t, held, "pending_delete", "build_superseded")
		if next := f.buildJobID(t, env.ID); next == job {
			t.Fatal("retry did not enqueue a new job")
		}
		retried := f.templateFor(t, env.ID, held)
		f.cube.release(held)
		f.cube.release(retried)
		f.waitResolved(t, env.ID, retried)
		f.makeDue(t, held)
		f.sweep(t)
		f.waitLedger(t, held, "deleted", "")
	})

	t.Run("drain only spec edit unbinds and reclaims", func(t *testing.T) {
		env, template := f.buildReady(t, 2300)
		disabled := f.cfg
		disabled.EnvironmentPrebuilds.Enabled = false
		drain := environments.NewPrebuilds(f.app.db, disabled, slog.New(slog.DiscardHandler))
		drain.Configure(f.client)
		restore := f.serveWith(t, disabled, drain)
		updateEnvironment(t, f.app, env.ID, `{"config":{"packages":{"type":"packages","pip":["demo"]},"resources":null}}`, http.StatusOK)
		restore()
		f.waitLedger(t, template, "pending_delete", "spec_unbound")
		var buildJob sql.NullInt64
		if err := f.app.pool.QueryRow(context.Background(), `SELECT build_job_id FROM environments WHERE external_id = $1`, env.ID).Scan(&buildJob); err != nil || buildJob.Valid {
			t.Fatalf("drain-only edit enqueued a build: %+v %v", buildJob, err)
		}
		if resolved := f.resolvedTemplate(t, env.ID); resolved != gcCustomBase {
			t.Fatalf("drain-only resolved template = %q", resolved)
		}
		f.makeDue(t, template)
		f.sweep(t)
		f.waitLedger(t, template, "deleted", "")
	})

	t.Run("legacy resolution is released on spec clear", func(t *testing.T) {
		env, template := f.buildReady(t, 2400)
		f.exec(t, `UPDATE environments SET resolved_build_job_id = NULL WHERE external_id = $1`, env.ID)
		f.exec(t, `DELETE FROM environment_prebuild_templates WHERE template_id = $1`, template)
		updateEnvironment(t, f.app, env.ID, `{"config":null}`, http.StatusOK)
		if row := f.mustLedger(t, template); row.state != "pending_delete" || row.reason != "spec_unbound" || row.apiURL != "" {
			t.Fatalf("legacy resolution release = %+v", row)
		}
	})

	t.Run("endpoint isolation and adoption", func(t *testing.T) {
		f.pendingRow(t, "tpl-other-endpoint", "https://other.example")
		f.pendingRow(t, "tpl-legacy-row", "")
		f.sweep(t)
		if f.cube.deleteCount("tpl-other-endpoint") != 0 || f.cube.deleteCount("tpl-legacy-row") != 0 {
			t.Fatal("ineligible endpoint rows were deleted")
		}
		settings := activeGC()
		settings.AdoptLegacyTemplates = true
		settings.AdoptedAPIURLs = []string{"https://other.example"}
		f.start(t, settings)
		f.makeDue(t, "tpl-other-endpoint", "tpl-legacy-row", f.oldReplica())
		f.sweep(t)
		for _, id := range []string{"tpl-other-endpoint", "tpl-legacy-row", f.oldReplica()} {
			if row := f.waitLedger(t, id, "deleted", ""); row.apiURL != f.cube.server.URL {
				t.Fatalf("adopted %s api_url = %q", id, row.apiURL)
			}
		}
		for _, header := range f.cube.authority {
			if header != "Bearer "+gcCubeKey {
				t.Fatalf("unexpected authorization header %q", header)
			}
		}
	})

	t.Run("durable schedule is idempotent", func(t *testing.T) {
		ctx := context.Background()
		if err := f.gc.Configure(ctx, f.client); err != nil {
			t.Fatal(err)
		}
		before, err := f.client.DurablePeriodicJobGet(ctx, gcSweepQueueKind)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.gc.Configure(ctx, f.client); err != nil {
			t.Fatal(err)
		}
		after, err := f.client.DurablePeriodicJobGet(ctx, gcSweepQueueKind)
		if err != nil || !before.NextRunAt.Equal(after.NextRunAt) {
			t.Fatalf("configure changed schedule: %+v %+v %v", before, after, err)
		}
		_, _ = f.client.DurablePeriodicJobDelete(ctx, gcSweepQueueKind)
	})
}
