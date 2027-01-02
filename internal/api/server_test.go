package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
)

func TestNewServerUsesDefaultLoggerForHTTPAccess(t *testing.T) {
	var logs bytes.Buffer
	previousDefault := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previousDefault)
	})

	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create code session credentials: %v", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create filestore credentials: %v", err)
	}
	server := NewServer(ServerDeps{
		CodeSessionCredentials: credentials,
		FilestoreCredentials:   filestoreCredentials,
	})
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	entries := parseSlogJSONLines(t, logs.String())
	if len(entries) != 2 {
		t.Fatalf("access log entries = %d, want 2: %s", len(entries), logs.String())
	}
	if entries[0]["component"] != "http" || entries[0]["msg"] != "http request" {
		t.Fatalf("unexpected request access log: %#v", entries[0])
	}
	if entries[1]["component"] != "http" || entries[1]["msg"] != "http response" {
		t.Fatalf("unexpected response access log: %#v", entries[1])
	}
}

func TestNewServerLoadsOptionalPricingConfig(t *testing.T) {
	const pricing = `pricing:
  response_costs:
    example:
      currency: CNY
      exchange_rate: "7.2"
      protocols:
        messages:
          non_streaming:
            amount_pointer: /receipt/amount
`
	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		content string
		missing bool
		warn    bool
		cost    bool
	}{
		{name: "未配置"},
		{name: "文件缺失", missing: true, warn: true},
		{name: "未知配置", content: "database: {}\n", warn: true},
		{name: "规则无效", content: "pricing:\n  response_costs:\n    example: {}\n", warn: true},
		{name: "映射校验失败", warn: true, cost: true, content: pricing + `llm_providers:
  model_list_capabilities:
    - base_url: https://gateway.example.com
      fields: {context_window: limit}
    - base_url: https://gateway.example.com/v1
      fields: {context_window: other}
`},
		{name: "映射为空", warn: true, cost: true, content: pricing + "llm_providers: null\n"},
		{name: "映射字段未知", warn: true, cost: true, content: pricing + "llm_providers: {unknown: true}\n"},
		{name: "映射类型错误", warn: true, cost: true, content: pricing + "llm_providers: {model_list_capabilities: invalid}\n"},
		{name: "规则生效", cost: true, content: pricing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			if tc.missing || tc.content != "" {
				path = filepath.Join(t.TempDir(), "optional.yaml")
			}
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			server := NewServer(ServerDeps{
				Config:                 config.Config{OptionalConfigFile: path},
				Logger:                 slog.New(slog.NewTextHandler(&logs, nil)),
				CodeSessionCredentials: credentials,
				FilestoreCredentials:   filestoreCredentials,
			})
			rule := server.billing.ResponseCost("example/model")
			cost := rule.ExtractFor("messages", false, []byte(`{"receipt":{"amount":"7.2"}}`))
			if (cost != nil) != tc.cost || cost != nil && cost.USDCents != 100 {
				t.Fatalf("费用提取结果不符：%+v", cost)
			}
			if bytes.Contains(logs.Bytes(), []byte("可选配置未加载")) != tc.warn {
				t.Fatalf("可选配置警告不符：%s", logs.String())
			}
		})
	}
}

func TestReadinessReportsMissingDependencies(t *testing.T) {
	t.Parallel()
	server := &Server{}
	response := httptest.NewRecorder()
	server.handleReadiness(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
	if body := response.Body.String(); !bytes.Contains([]byte(body), []byte(`"database":"unavailable"`)) || !bytes.Contains([]byte(body), []byte(`"tunnel_nats":"unavailable"`)) || !bytes.Contains([]byte(body), []byte(`"tunnel_redis":"unavailable"`)) {
		t.Fatalf("readiness body = %s", body)
	}
}
