//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/jackc/pgx/v5/pgxpool"
)

type environmentAPIResponse struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Config      json.RawMessage `json:"config"`
	Metadata    json.RawMessage `json:"metadata"`
	Scope       *string         `json:"scope"`
	State       string          `json:"state"`
	ArchivedAt  *string         `json:"archived_at"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`
}

type environmentPageAPIResponse struct {
	Data     []environmentAPIResponse `json:"data"`
	NextPage *string                  `json:"next_page"`
}

type environmentWorkAPIResponse struct {
	ID                string          `json:"id"`
	Type              string          `json:"type"`
	EnvironmentID     string          `json:"environment_id"`
	Data              json.RawMessage `json:"data"`
	Metadata          json.RawMessage `json:"metadata"`
	State             string          `json:"state"`
	AcknowledgedAt    *string         `json:"acknowledged_at"`
	StartedAt         *string         `json:"started_at"`
	LatestHeartbeatAt *string         `json:"latest_heartbeat_at"`
	StopRequestedAt   *string         `json:"stop_requested_at"`
	StoppedAt         *string         `json:"stopped_at"`
}

type environmentWorkPageAPIResponse struct {
	Data     []environmentWorkAPIResponse `json:"data"`
	NextPage *string                      `json:"next_page"`
}

type environmentHeartbeatAPIResponse struct {
	Type          string `json:"type"`
	LastHeartbeat string `json:"last_heartbeat"`
	LeaseExtended bool   `json:"lease_extended"`
	State         string `json:"state"`
	TTLSeconds    int    `json:"ttl_seconds"`
}

type environmentWorkStatsAPIResponse struct {
	Type           string  `json:"type"`
	Depth          int     `json:"depth"`
	Pending        int     `json:"pending"`
	OldestQueuedAt *string `json:"oldest_queued_at"`
	WorkersPolling *int    `json:"workers_polling"`
}

func TestEnvironmentsAPI(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("environments-bucket"))
	defer app.close()

	t.Run("failure invalid config type", func(t *testing.T) {
		resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments?beta=true", strings.NewReader(`{"name":"bad","config":{"type":"unknown"}}`), defaultTestKey, true)
		assertError(t, resp, http.StatusBadRequest, "invalid_request_error")
	})

	t.Run("failure invalid limited host", func(t *testing.T) {
		body := `{"name":"bad-host","config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["https://example.com"]}}}`
		resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments?beta=true", strings.NewReader(body), defaultTestKey, true)
		assertError(t, resp, http.StatusBadRequest, "invalid_request_error")
	})

	t.Run("failure package URL credentials", func(t *testing.T) {
		body := `{"name":"bad-package-credentials","config":{"type":"cloud","packages":{"pip":["pkg @ https://user:secret-token@example.test/private.whl"]}}}`
		resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments?beta=true", strings.NewReader(body), defaultTestKey, true)
		assertError(t, resp, http.StatusBadRequest, "invalid_request_error")
	})

	t.Run("success create without beta and retrieve with beta", func(t *testing.T) {
		const name = "env-api-without-beta"
		resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments", strings.NewReader(`{"name":"`+name+`"}`), defaultTestKey, false)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
		}
		var created environmentAPIResponse
		decodeJSON(t, resp.Body, &created)
		if created.ID == "" || created.Name != name || created.Type != "environment" {
			t.Fatalf("unexpected created environment: %+v", created)
		}
		defer cleanupEnvironmentRows(t, app.pool, created.ID)

		resp = doEnvironmentRequest(t, app, http.MethodGet, "/v1/environments/"+created.ID+"?beta=true", nil, defaultTestKey, true)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("retrieve environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
		}
		var retrieved environmentAPIResponse
		decodeJSON(t, resp.Body, &retrieved)
		if retrieved.ID != created.ID || retrieved.Name != name || retrieved.Type != created.Type {
			t.Fatalf("unexpected retrieved environment: %+v", retrieved)
		}
	})

	t.Run("success create update archive list delete and work lifecycle", func(t *testing.T) {
		first := createEnvironment(t, app, `{"name":"env-api-default"}`)
		defer cleanupEnvironmentRows(t, app.pool, first.ID)
		if first.Type != "environment" || first.Description != "" {
			t.Fatalf("unexpected default environment: %+v", first)
		}
		if first.State != "active" {
			t.Fatalf("default environment state = %s, want active", first.State)
		}
		if first.Scope == nil || *first.Scope != "organization" {
			t.Fatalf("default environment scope = %v, want organization", first.Scope)
		}
		assertRawContains(t, first.Config, `"type":"cloud"`)
		assertRawContains(t, first.Config, `"packages"`)
		assertRawContains(t, first.Config, `"networking"`)
		assertRawContains(t, first.Config, `"init_script":""`)
		assertRawContains(t, first.Config, `"environment":{}`)
		assertRawContains(t, first.Config, `"allowed_hosts":[]`)
		assertRawContains(t, first.Config, `"allow_mcp_servers":false`)
		assertRawContains(t, first.Config, `"allow_package_managers":false`)

		scope := "organization"
		configured := createEnvironment(t, app, `{
			"name":"env-api-configured",
			"description":"configured",
			"metadata":{"a":"b"},
			"scope":"organization",
			"config":{
				"type":"cloud",
				"packages":{"pip":["numpy"],"npm":["typescript"]},
				"networking":{"type":"limited","allowed_hosts":["*.example.com"],"allow_package_managers":true}
			}
		}`)
		defer cleanupEnvironmentRows(t, app.pool, configured.ID)
		if configured.Scope == nil || *configured.Scope != scope {
			t.Fatalf("configured scope = %v, want organization", configured.Scope)
		}
		assertRawContains(t, configured.Config, `"pip":["numpy"]`)
		assertRawContains(t, configured.Config, `"allowed_hosts":["*.example.com"]`)

		updated := updateEnvironment(t, app, configured.ID, `{
			"name":"env-api-configured-v2",
			"description":null,
			"metadata":{"a":"","c":"d"},
			"config":{"type":"cloud","packages":{"apt":["git"]},"networking":null}
		}`, http.StatusOK)
		if updated.Name != "env-api-configured-v2" || updated.Description != "" {
			t.Fatalf("unexpected updated environment: %+v", updated)
		}
		assertRawContains(t, updated.Metadata, `"c":"d"`)
		assertRawNotContains(t, updated.Metadata, `"a"`)
		assertRawContains(t, updated.Config, `"apt":["git"]`)
		assertRawContains(t, updated.Config, `"type":"unrestricted"`)

		page1 := listEnvironments(t, app, "limit=1")
		if len(page1.Data) != 1 || page1.NextPage == nil {
			t.Fatalf("unexpected first environments page: %+v", page1)
		}
		page2 := listEnvironments(t, app, "limit=1&page="+url.QueryEscape(*page1.NextPage))
		if len(page2.Data) != 1 {
			t.Fatalf("unexpected second environments page: %+v", page2)
		}

		archived := archiveEnvironment(t, app, first.ID)
		if archived.ArchivedAt == nil {
			t.Fatalf("archived_at = nil")
		}
		if archived.State != "archived" {
			t.Fatalf("archived state = %s, want archived", archived.State)
		}
		defaultPage := listEnvironments(t, app, "")
		if containsEnvironment(defaultPage.Data, first.ID) {
			t.Fatalf("default list included archived environment: %+v", defaultPage.Data)
		}
		archivedPage := listEnvironments(t, app, "include_archived=true")
		if !containsEnvironment(archivedPage.Data, first.ID) {
			t.Fatalf("include_archived list missing environment: %+v", archivedPage.Data)
		}

		record, err := app.db.GetEnvironment(context.Background(), getDefaultDBIDs(t, app.pool).WorkspaceUUID, configured.ID)
		if err != nil {
			t.Fatalf("get environment db record: %v", err)
		}
		envKey := "sk-ant-env-test"
		if err := app.db.CreateEnvironmentKey(context.Background(), db.EnvironmentKey{
			ExternalID:            "envkey_test",
			OrganizationUUID:      record.OrganizationUUID,
			WorkspaceUUID:         record.WorkspaceUUID,
			EnvironmentUUID:       record.UUID,
			EnvironmentExternalID: record.ExternalID,
		}, auth.HashAPIKey(envKey)); err != nil {
			t.Fatalf("create environment key: %v", err)
		}
		workID, workSessionID := createEnvironmentWork(t, app, record)
		defer cleanupEnvironmentWorkRows(t, app.pool, workID)

		polled := pollEnvironmentWork(t, app, configured.ID, envKey)
		if polled.ID != workID || polled.State != "queued" {
			t.Fatalf("unexpected polled work: %+v", polled)
		}
		assertEnvironmentSessionWorkData(t, polled, workSessionID)
		retrieved := retrieveEnvironmentWork(t, app, configured.ID, workID, envKey)
		assertEnvironmentSessionWorkData(t, retrieved, workSessionID)
		acked := postEnvironmentWork(t, app, configured.ID, workID, "ack", nil, envKey)
		if acked.State != "starting" || acked.AcknowledgedAt == nil || acked.StartedAt == nil {
			t.Fatalf("unexpected acked work: %+v", acked)
		}
		assertEnvironmentSessionWorkData(t, acked, workSessionID)
		heartbeat := heartbeatEnvironmentWork(t, app, configured.ID, workID, "NO_HEARTBEAT", envKey)
		if heartbeat.Type != "work_heartbeat" || heartbeat.State != "active" || heartbeat.LastHeartbeat == "" || heartbeat.TTLSeconds != 60 {
			t.Fatalf("unexpected heartbeat: %+v", heartbeat)
		}
		staleResp := doEnvironmentBearerRequest(t, app, http.MethodPost, "/v1/environments/"+configured.ID+"/work/"+workID+"/heartbeat?beta=true&expected_last_heartbeat=wrong", nil, envKey, true)
		assertError(t, staleResp, http.StatusPreconditionFailed, "invalid_request_error")

		updatedWork := updateEnvironmentWork(t, app, configured.ID, workID, `{"metadata":{"state":"seen"}}`, envKey)
		assertRawContains(t, updatedWork.Metadata, `"state":"seen"`)
		assertEnvironmentSessionWorkData(t, updatedWork, workSessionID)
		workPage := listEnvironmentWork(t, app, configured.ID, envKey)
		if len(workPage.Data) != 1 || workPage.Data[0].ID != workID {
			t.Fatalf("unexpected work page: %+v", workPage)
		}
		assertEnvironmentSessionWorkData(t, workPage.Data[0], workSessionID)
		stats := environmentWorkStats(t, app, configured.ID, envKey)
		if stats.Type != "work_queue_stats" || stats.Pending != 1 || stats.WorkersPolling == nil || *stats.WorkersPolling != 1 {
			t.Fatalf("unexpected work stats: %+v", stats)
		}
		stopping := postEnvironmentWork(t, app, configured.ID, workID, "stop", strings.NewReader(`{"force":false}`), envKey)
		if stopping.State != "stopping" || stopping.StopRequestedAt == nil {
			t.Fatalf("unexpected stopping work: %+v", stopping)
		}
		assertStopStateHeartbeatNoWrite(t, app, record.WorkspaceUUID, configured.ID, workID, "stopping", heartbeat.LastHeartbeat, envKey)
		stopped := postEnvironmentWork(t, app, configured.ID, workID, "stop", strings.NewReader(`{"force":true}`), envKey)
		if stopped.State != "stopped" || stopped.StoppedAt == nil {
			t.Fatalf("unexpected stopped work: %+v", stopped)
		}
		assertEnvironmentSessionWorkData(t, stopped, workSessionID)
		assertStopStateHeartbeatNoWrite(t, app, record.WorkspaceUUID, configured.ID, workID, "stopped", heartbeat.LastHeartbeat, envKey)

		deleteEnvironment(t, app, configured.ID)
	})
}

func TestOfficialSDKEnvironmentPackagesRoundTrip(t *testing.T) {
	ctx := context.Background()
	app := newTestAppWithStore(t, nil, newFakeStore("environment-sdk-packages-bucket"))
	defer app.close()
	client := anthropic.NewClient(option.WithBaseURL(app.baseURL), option.WithAPIKey(defaultTestKey))
	createdPackages := anthropic.BetaPackagesParams{
		Type: anthropic.BetaPackagesParamsTypePackages, Apt: []string{"ffmpeg"}, Cargo: []string{"ripgrep@14.1.1"},
		Gem: []string{"rake:13.2.1"}, Go: []string{"golang.org/x/tools/cmd/goimports@v0.35.0"},
		Npm: []string{"typescript@5.9.3"}, Pip: []string{"numpy==2.3.5"},
	}
	created, err := client.Beta.Environments.New(ctx, anthropic.BetaEnvironmentNewParams{
		Name: "sdk-packages-" + strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", ""),
		Config: anthropic.BetaEnvironmentNewParamsConfigUnion{OfCloud: &anthropic.BetaCloudConfigParams{
			Packages: createdPackages,
		}},
	})
	if err != nil {
		t.Fatalf("SDK create environment: %v", err)
	}
	defer cleanupEnvironmentRows(t, app.pool, created.ID)

	updatedPackages := anthropic.BetaPackagesParams{
		Type: anthropic.BetaPackagesParamsTypePackages, Apt: []string{"jq"}, Pip: []string{"httpx==0.28.1"},
	}
	_, err = client.Beta.Environments.Update(ctx, created.ID, anthropic.BetaEnvironmentUpdateParams{
		Config: anthropic.BetaEnvironmentUpdateParamsConfigUnion{OfCloud: &anthropic.BetaCloudConfigParams{
			Packages: updatedPackages,
		}},
	})
	if err != nil {
		t.Fatalf("SDK update environment: %v", err)
	}

	got, err := client.Beta.Environments.Get(ctx, created.ID, anthropic.BetaEnvironmentGetParams{})
	if err != nil {
		t.Fatalf("SDK get environment: %v", err)
	}
	packages := got.Config.Packages
	if packages.Type != anthropic.BetaPackagesTypePackages ||
		len(packages.Apt) != 1 || packages.Apt[0] != "jq" ||
		len(packages.Pip) != 1 || packages.Pip[0] != "httpx==0.28.1" ||
		len(packages.Cargo) != 0 || len(packages.Gem) != 0 || len(packages.Go) != 0 || len(packages.Npm) != 0 {
		t.Fatalf("SDK packages = %#v, want normalized jq/httpx packages", packages)
	}
}

func TestEnvironmentsSchemaHasNoForeignKeys(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("environments-schema-bucket"))
	defer app.close()

	var foreignKeyCount int
	if err := app.pool.QueryRow(context.Background(), `
		select count(*)
		from pg_constraint con
		join pg_class cls on cls.oid = con.conrelid
		join pg_namespace ns on ns.oid = cls.relnamespace
		where con.contype = 'f'
			and ns.oid = current_schema()::regnamespace
			and cls.relname in ('environments', 'environment_keys', 'environment_work', 'environment_worker_polls', 'environment_sandboxes')
	`).Scan(&foreignKeyCount); err != nil {
		t.Fatalf("count environments foreign keys: %v", err)
	}
	if foreignKeyCount != 0 {
		t.Fatalf("environments foreign key count = %d, want 0", foreignKeyCount)
	}
}

func TestEnvironmentsRetrievePersistedResource(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("environments-fixture-bucket"))
	defer app.close()

	created := createEnvironment(t, app, `{"name":"persisted-environment","config":{"init_script":"","environment":{}},"scope":"organization"}`)
	defer cleanupEnvironmentRows(t, app.pool, created.ID)

	resp := doEnvironmentRequest(t, app, http.MethodGet, "/v1/environments/"+created.ID+"?beta=true", nil, defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fixture environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var env environmentAPIResponse
	decodeJSON(t, resp.Body, &env)
	if env.ID != created.ID {
		t.Fatalf("unexpected fixture environment: %+v", env)
	}
	if env.State != "active" {
		t.Fatalf("fixture state = %s, want active", env.State)
	}
	if env.Scope == nil || *env.Scope != "organization" {
		t.Fatalf("fixture scope = %v, want organization", env.Scope)
	}
	assertRawContains(t, env.Config, `"init_script":""`)
	assertRawContains(t, env.Config, `"environment":{}`)
}

func doEnvironmentRequest(t *testing.T, app *testApp, method, path string, body io.Reader, key string, betaHeader bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, app.baseURL+path, body)
	if err != nil {
		t.Fatalf("new environment request: %v", err)
	}
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	if betaHeader {
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatalf("do environment request: %v", err)
	}
	return resp
}

func doEnvironmentBearerRequest(t *testing.T, app *testApp, method, path string, body io.Reader, key string, betaHeader bool) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, app.baseURL+path, body)
	if err != nil {
		t.Fatalf("new environment bearer request: %v", err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Anthropic-Worker-ID", "worker-test")
	if betaHeader {
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatalf("do environment bearer request: %v", err)
	}
	return resp
}

func TestEnvironmentListFilters(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("environment-filters-bucket"))
	defer app.close()
	t.Run("invalid status", func(t *testing.T) {
		resp := doEnvironmentRequest(t, app, http.MethodGet, "/v1/environments?beta=true&status=invalid", nil, defaultTestKey, true)
		assertError(t, resp, http.StatusBadRequest, "invalid_request_error")
	})
	t.Run("search and status paginate matching rows", func(t *testing.T) {
		prefix := "Filter_%" + uuid.NewV4().String()
		first := createEnvironment(t, app, `{"name":"`+prefix+` alpha"}`)
		defer cleanupEnvironmentRows(t, app.pool, first.ID)
		second := createEnvironment(t, app, `{"name":"`+prefix+` beta"}`)
		defer cleanupEnvironmentRows(t, app.pool, second.ID)
		archiveEnvironment(t, app, first.ID)
		search := url.QueryEscape(strings.ToUpper(prefix))
		page := listEnvironments(t, app, "search="+search+"&include_archived=true&limit=1")
		if len(page.Data) != 1 || page.NextPage == nil {
			t.Fatalf("filtered first page = %+v", page)
		}
		next := listEnvironments(t, app, "search="+search+"&include_archived=true&limit=1&page="+url.QueryEscape(*page.NextPage))
		if len(next.Data) != 1 || next.NextPage != nil || page.Data[0].ID == next.Data[0].ID {
			t.Fatalf("filtered next page = %+v", next)
		}
		active := listEnvironments(t, app, "search="+search+"&status=active&include_archived=true")
		if len(active.Data) != 1 || active.Data[0].ID != second.ID {
			t.Fatalf("active page = %+v", active)
		}
		archived := listEnvironments(t, app, "search="+search+"&status=archived")
		if len(archived.Data) != 1 || archived.Data[0].ID != first.ID {
			t.Fatalf("archived page = %+v", archived)
		}
		exact := listEnvironments(t, app, "search="+url.QueryEscape(second.ID))
		if len(exact.Data) != 1 || exact.Data[0].ID != second.ID {
			t.Fatalf("exact ID page = %+v", exact)
		}
		empty := listEnvironments(t, app, "search="+url.QueryEscape(prefix+" missing"))
		if len(empty.Data) != 0 {
			t.Fatalf("unmatched page = %+v", empty)
		}
	})
}

func createEnvironment(t *testing.T, app *testApp, body string) environmentAPIResponse {
	t.Helper()
	resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments?beta=true", strings.NewReader(body), defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var env environmentAPIResponse
	decodeJSON(t, resp.Body, &env)
	if env.ID == "" {
		t.Fatalf("create environment returned empty id: %+v", env)
	}
	return env
}

func updateEnvironment(t *testing.T, app *testApp, envID, body string, wantStatus int) environmentAPIResponse {
	t.Helper()
	resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"?beta=true", strings.NewReader(body), defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		t.Fatalf("update environment status = %d, want %d: %s", resp.StatusCode, wantStatus, readAll(t, resp.Body))
	}
	var env environmentAPIResponse
	if wantStatus == http.StatusOK {
		decodeJSON(t, resp.Body, &env)
	}
	return env
}

func listEnvironments(t *testing.T, app *testApp, query string) environmentPageAPIResponse {
	t.Helper()
	path := "/v1/environments?beta=true"
	if query != "" {
		path += "&" + query
	}
	resp := doEnvironmentRequest(t, app, http.MethodGet, path, nil, defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list environments status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var page environmentPageAPIResponse
	decodeJSON(t, resp.Body, &page)
	return page
}

func archiveEnvironment(t *testing.T, app *testApp, envID string) environmentAPIResponse {
	t.Helper()
	resp := doEnvironmentRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"/archive?beta=true", nil, defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var env environmentAPIResponse
	decodeJSON(t, resp.Body, &env)
	return env
}

func deleteEnvironment(t *testing.T, app *testApp, envID string) {
	t.Helper()
	resp := doEnvironmentRequest(t, app, http.MethodDelete, "/v1/environments/"+envID+"?beta=true", nil, defaultTestKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete environment status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
}

func pollEnvironmentWork(t *testing.T, app *testApp, envID, envKey string) environmentWorkAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodGet, "/v1/environments/"+envID+"/work/poll?beta=true&block_ms=1", nil, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("poll work status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var work environmentWorkAPIResponse
	decodeJSON(t, resp.Body, &work)
	return work
}

func retrieveEnvironmentWork(t *testing.T, app *testApp, envID, workID, envKey string) environmentWorkAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodGet, "/v1/environments/"+envID+"/work/"+workID+"?beta=true", nil, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retrieve work status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var work environmentWorkAPIResponse
	decodeJSON(t, resp.Body, &work)
	return work
}

func postEnvironmentWork(t *testing.T, app *testApp, envID, workID, action string, body io.Reader, envKey string) environmentWorkAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"/"+action+"?beta=true", body, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s work status = %d, want 200: %s", action, resp.StatusCode, readAll(t, resp.Body))
	}
	var work environmentWorkAPIResponse
	decodeJSON(t, resp.Body, &work)
	return work
}

func heartbeatEnvironmentWork(t *testing.T, app *testApp, envID, workID, expected, envKey string) environmentHeartbeatAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"/heartbeat?beta=true&expected_last_heartbeat="+url.QueryEscape(expected)+"&desired_ttl_seconds=0", nil, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat work status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var heartbeat environmentHeartbeatAPIResponse
	decodeJSON(t, resp.Body, &heartbeat)
	return heartbeat
}

func assertStopStateHeartbeatNoWrite(t *testing.T, app *testApp, workspaceUUID, envID, workID, wantState, matchingHeartbeat, envKey string) {
	t.Helper()
	before, err := app.db.GetEnvironmentWork(context.Background(), workspaceUUID, envID, workID)
	if err != nil {
		t.Fatalf("get %s work before heartbeat: %v", wantState, err)
	}
	for _, expected := range []string{matchingHeartbeat, "wrong-heartbeat"} {
		resp := doEnvironmentBearerRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"/heartbeat?beta=true&expected_last_heartbeat="+url.QueryEscape(expected)+"&desired_ttl_seconds=120", nil, envKey, true)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s heartbeat (%s) status = %d, want 200: %s", wantState, expected, resp.StatusCode, readAll(t, resp.Body))
		}
		var hb environmentHeartbeatAPIResponse
		decodeJSON(t, resp.Body, &hb)
		_ = resp.Body.Close()
		if hb.Type != "work_heartbeat" || hb.State != wantState || hb.LeaseExtended || hb.LastHeartbeat != matchingHeartbeat || hb.TTLSeconds != 60 {
			t.Fatalf("%s heartbeat (%s) = %+v, want state=%s lease_extended=false last_heartbeat=%s ttl=60", wantState, expected, hb, wantState, matchingHeartbeat)
		}
		after, err := app.db.GetEnvironmentWork(context.Background(), workspaceUUID, envID, workID)
		if err != nil {
			t.Fatalf("get %s work after heartbeat: %v", wantState, err)
		}
		if after.LatestHeartbeatAt == nil || before.LatestHeartbeatAt == nil || !after.LatestHeartbeatAt.Equal(*before.LatestHeartbeatAt) ||
			after.HeartbeatTTLSeconds == nil || before.HeartbeatTTLSeconds == nil || *after.HeartbeatTTLSeconds != *before.HeartbeatTTLSeconds ||
			!after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("%s heartbeat (%s) mutated DB row: before=(hb=%v ttl=%v upd=%v) after=(hb=%v ttl=%v upd=%v)",
				wantState, expected, before.LatestHeartbeatAt, before.HeartbeatTTLSeconds, before.UpdatedAt,
				after.LatestHeartbeatAt, after.HeartbeatTTLSeconds, after.UpdatedAt)
		}
	}
}

func updateEnvironmentWork(t *testing.T, app *testApp, envID, workID, body, envKey string) environmentWorkAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"?beta=true", strings.NewReader(body), envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update work status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var work environmentWorkAPIResponse
	decodeJSON(t, resp.Body, &work)
	return work
}

func listEnvironmentWork(t *testing.T, app *testApp, envID, envKey string) environmentWorkPageAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodGet, "/v1/environments/"+envID+"/work?beta=true", nil, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list work status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var page environmentWorkPageAPIResponse
	decodeJSON(t, resp.Body, &page)
	return page
}

func environmentWorkStats(t *testing.T, app *testApp, envID, envKey string) environmentWorkStatsAPIResponse {
	t.Helper()
	resp := doEnvironmentBearerRequest(t, app, http.MethodGet, "/v1/environments/"+envID+"/work/stats?beta=true", nil, envKey, true)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("work stats status = %d, want 200: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	var stats environmentWorkStatsAPIResponse
	decodeJSON(t, resp.Body, &stats)
	return stats
}

func createEnvironmentWork(t *testing.T, app *testApp, env db.Environment) (string, string) {
	t.Helper()
	now := time.Now().UTC()
	dbIDs := getDefaultDBIDs(t, app.pool)
	workID, err := ids.New("work_")
	if err != nil {
		t.Fatalf("new work id: %v", err)
	}
	sessionID := "sesn_environment_work_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	sessionUUID := uuid.NewV4().String()
	_, _, _, work, err := app.db.CreateSession(context.Background(), db.CreateSessionInput{
		Session: db.Session{
			UUID: sessionUUID, ExternalID: sessionID, OrganizationUUID: env.OrganizationUUID,
			WorkspaceUUID: env.WorkspaceUUID, CreatedByAPIKeyUUID: dbIDs.APIKeyUUID,
			EnvironmentUUID: env.UUID, EnvironmentExternalID: env.ExternalID,
			AgentUUID: uuid.NewV4().String(), AgentExternalID: "agent_environment_work_test", AgentVersion: 1,
			AgentSnapshot: json.RawMessage(`{}`), Metadata: json.RawMessage(`{}`), VaultIDs: []string{},
			Status: "idle", Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`),
			OutcomeEvaluations: json.RawMessage(`[]`), CreatedAt: now, UpdatedAt: now,
		},
		Thread: db.SessionThread{
			UUID: uuid.NewV4().String(), ExternalID: "sthr_environment_work_" + strings.ReplaceAll(uuid.NewV4().String(), "-", ""),
			OrganizationUUID: env.OrganizationUUID, WorkspaceUUID: env.WorkspaceUUID,
			AgentSnapshot: json.RawMessage(`{}`), Status: "idle", Usage: json.RawMessage(`{}`), Stats: json.RawMessage(`{}`), CreatedAt: now,
		},
		Work: db.EnvironmentWork{
			UUID: uuid.NewV4().String(), ExternalID: workID, OrganizationUUID: env.OrganizationUUID,
			WorkspaceUUID: env.WorkspaceUUID, EnvironmentUUID: env.UUID, EnvironmentExternalID: env.ExternalID,
			Metadata: json.RawMessage(`{}`), State: "queued", CreatedAt: now,
		},
	})
	if err != nil {
		t.Fatalf("create environment session work: %v", err)
	}
	if work.SessionUUID != sessionUUID || work.SessionExternalID != sessionID {
		t.Fatalf("created environment work session link = (%q, %q), want (%q, %q)", work.SessionUUID, work.SessionExternalID, sessionUUID, sessionID)
	}
	return workID, sessionID
}

func assertEnvironmentSessionWorkData(t *testing.T, work environmentWorkAPIResponse, sessionID string) {
	t.Helper()
	var data map[string]string
	if err := json.Unmarshal(work.Data, &data); err != nil {
		t.Fatalf("decode environment work data: %v", err)
	}
	if len(data) != 2 || data["id"] != sessionID || data["type"] != "session" {
		t.Fatalf("environment work data = %+v, want session %q", data, sessionID)
	}
}

func containsEnvironment(environments []environmentAPIResponse, id string) bool {
	for _, env := range environments {
		if env.ID == id {
			return true
		}
	}
	return false
}

func cleanupEnvironmentRows(t *testing.T, pool *pgxpool.Pool, envID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `delete from environment_sandboxes where environment_external_id = $1`, envID); err != nil {
		t.Fatalf("cleanup environment sandboxes: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `delete from environment_work where environment_external_id = $1`, envID); err != nil {
		t.Fatalf("cleanup environment work: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `delete from environment_worker_polls where environment_external_id = $1`, envID); err != nil {
		t.Fatalf("cleanup environment worker polls: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `delete from environment_keys where environment_external_id = $1`, envID); err != nil {
		t.Fatalf("cleanup environment keys: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `delete from environments where external_id = $1`, envID); err != nil {
		t.Fatalf("cleanup environment: %v", err)
	}
}

func cleanupEnvironmentWorkRows(t *testing.T, pool *pgxpool.Pool, workID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `delete from environment_sandboxes where work_external_id = $1`, workID); err != nil {
		t.Fatalf("cleanup work sandboxes: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `delete from environment_work where external_id = $1`, workID); err != nil {
		t.Fatalf("cleanup work: %v", err)
	}
}
