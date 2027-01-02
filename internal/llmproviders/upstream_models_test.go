package llmproviders

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestListUpstreamModelsRejectsMissingClientAndNonSuccess(t *testing.T) {
	if _, err := ListUpstreamModels(context.Background(), nil, Upstream{BaseURL: "https://example.com"}, config.OptionalLLMProvidersConfig{}); !errors.Is(err, ErrUpstreamModels) {
		t.Fatalf("ListUpstreamModels() error = %v, want ErrUpstreamModels", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	_, err := ListUpstreamModels(context.Background(), server.Client(), Upstream{BaseURL: server.URL, APIKey: "secret"}, config.OptionalLLMProvidersConfig{})
	if !errors.Is(err, ErrUpstreamModels) {
		t.Fatalf("ListUpstreamModels() error = %v, want ErrUpstreamModels", err)
	}
}

func TestListUpstreamModelsReadsAnthropicModelIDs(t *testing.T) {
	var gotPath, gotKey, gotBearer, gotVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Api-Key")
		gotBearer = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("Anthropic-Version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"type":"model","id":"glm-4.7"},{"id":"kimi-k2.5"},{"id":"glm-4.7"}]}`)
	}))
	t.Cleanup(server.Close)

	modelIDs, err := ListUpstreamModels(context.Background(), NewHTTPClientWithConfig(time.Second, config.LLMProvidersConfig{AllowInsecure: true}), Upstream{
		BaseURL: server.URL + "/anthropic",
		APIKey:  "live-secret",
	}, config.OptionalLLMProvidersConfig{})
	if err != nil {
		t.Fatalf("ListUpstreamModels() error = %v", err)
	}
	if gotPath != "/anthropic/v1/models" || gotKey != "live-secret" || gotBearer != "Bearer live-secret" || gotVersion != anthropicVersion {
		t.Fatalf("upstream request path=%q key=%q bearer=%q version=%q", gotPath, gotKey, gotBearer, gotVersion)
	}
	if len(modelIDs) != 2 || modelIDs[0].ID != "glm-4.7" || modelIDs[1].ID != "kimi-k2.5" {
		t.Fatalf("model IDs = %#v", modelIDs)
	}
}

func TestApplyAPIKeySetsAnthropicAndBearerHeaders(t *testing.T) {
	headers := http.Header{
		"X-Api-Key":     {"caller-key"},
		"Authorization": {"Bearer caller-key"},
	}

	ApplyAPIKey(headers, "provider-key")

	if headers.Get("X-Api-Key") != "provider-key" || headers.Get("Authorization") != "Bearer provider-key" {
		t.Fatalf("provider authentication headers = %#v", headers)
	}
}

func TestApplyDefaultAnthropicVersionSetsMissingHeader(t *testing.T) {
	headers := http.Header{}

	ApplyDefaultAnthropicVersion(headers)

	if headers.Get("Anthropic-Version") != anthropicVersion {
		t.Fatalf("Anthropic-Version = %q, want %q", headers.Get("Anthropic-Version"), anthropicVersion)
	}
}

func TestApplyDefaultAnthropicVersionKeepsCallerHeader(t *testing.T) {
	headers := http.Header{"Anthropic-Version": {"2024-01-01"}}

	ApplyDefaultAnthropicVersion(headers)

	if values := headers.Values("Anthropic-Version"); len(values) != 1 || values[0] != "2024-01-01" {
		t.Fatalf("Anthropic-Version = %#v, want caller value", values)
	}
}

func TestMessageRequestModelRejectsDuplicateTopLevelModel(t *testing.T) {
	_, err := MessageRequestModel([]byte(`{"model":"configured","model":"not-configured"}`))
	if !errors.Is(err, ErrDuplicateRequestModel) {
		t.Fatalf("MessageRequestModel() error = %v, want ErrDuplicateRequestModel", err)
	}
}

func TestMessageRequestModelRejectsSurroundingWhitespace(t *testing.T) {
	_, err := MessageRequestModel([]byte(`{"model":" configured "}`))
	if !errors.Is(err, ErrRequestModelWhitespace) {
		t.Fatalf("MessageRequestModel() error = %v, want ErrRequestModelWhitespace", err)
	}
}

func TestListUpstreamModelsAcceptsBearerAndRejectsErrorEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer live-secret" {
			_, _ = io.WriteString(w, `{"code":1001,"msg":"missing Authorization","success":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"glm-4.7"},{"id":"glm-5.3"}]}`)
	}))
	t.Cleanup(server.Close)

	if _, err := parseUpstreamModels([]byte(`{"code":1001,"msg":"missing Authorization","success":false}`), config.ModelListFields{}); !errors.Is(err, ErrUpstreamModels) {
		t.Fatalf("parseUpstreamModels(error envelope) error = %v, want ErrUpstreamModels", err)
	}

	modelIDs, err := ListUpstreamModels(context.Background(), NewHTTPClientWithConfig(time.Second, config.LLMProvidersConfig{AllowInsecure: true}), Upstream{
		BaseURL: server.URL + "/api/anthropic",
		APIKey:  "live-secret",
	}, config.OptionalLLMProvidersConfig{})
	if err != nil {
		t.Fatalf("ListUpstreamModels() error = %v", err)
	}
	if len(modelIDs) != 2 || modelIDs[0].ID != "glm-4.7" || modelIDs[1].ID != "glm-5.3" {
		t.Fatalf("model IDs = %#v", modelIDs)
	}
}

func TestParseUpstreamModelsDistinguishesEmptyAndMalformedPages(t *testing.T) {
	for _, body := range []string{`{"object":"list"}`, `{"data":[{"id":42}]}`, `{"data":[false]}`} {
		if _, err := parseUpstreamModels([]byte(body), config.ModelListFields{}); !errors.Is(err, ErrUpstreamModels) {
			t.Fatalf("parseUpstreamModels(%s) error = %v, want ErrUpstreamModels", body, err)
		}
	}
	modelIDs, err := parseUpstreamModels([]byte(`{"data":[]}`), config.ModelListFields{})
	if err != nil || len(modelIDs) != 0 {
		t.Fatalf("parseUpstreamModels(empty) = (%#v, %v), want empty success", modelIDs, err)
	}
}

func TestMergeModelsFillsOnlyMissingFieldsAtLimit(t *testing.T) {
	saved := db.LLMModels{
		{ID: "a", Name: "Custom", ContextWindow: new(100000), InputModalities: []string{"text"}},
		{ID: "b", MaxOutputTokens: new(4096)},
		{ID: "c"},
	}
	live := db.LLMModels{{ID: "extra"}}
	for _, id := range []string{"b", "a", "c"} {
		live = append(live, db.LLMModel{ID: id, ContextWindow: new(200000), MaxOutputTokens: new(32768), InputModalities: []string{"text", "image"}})
	}
	want := db.LLMModels{
		{ID: "a", Name: "Custom", ContextWindow: new(100000), MaxOutputTokens: new(32768), InputModalities: []string{"text"}},
		{ID: "b", ContextWindow: new(200000), MaxOutputTokens: new(4096), InputModalities: []string{"text", "image"}},
		live[3],
	}
	got := MergeModels(saved, live, len(saved))
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(MergeModels(got, live, len(saved)), want) {
		t.Fatalf("合并后模型参数错误：%+v", got)
	}
}

func TestMergeModelsKeepsExistingOrderAndCaps(t *testing.T) {
	merged := MergeModels(db.LLMModels{{ID: "kimi-k2.5"}, {}}, db.LLMModels{{ID: "glm-4.7"}, {ID: "kimi-k2.5"}, {ID: "qwen-max"}}, 2)
	if len(merged) != 2 || merged[0].ID != "kimi-k2.5" || merged[1].ID != "glm-4.7" {
		t.Fatalf("MergeModels() = %#v", merged)
	}
}

func TestMergeModelsChecksSingleCapacityCompatibility(t *testing.T) {
	saved := db.LLMModels{
		{ID: "window-only", ContextWindow: new(100000)},
		{ID: "output-only", MaxOutputTokens: new(150000)},
		{ID: "pair"},
		{ID: "compatible", ContextWindow: new(200000)},
	}
	live := db.LLMModels{
		{ID: "window-only", ContextWindow: new(200000), MaxOutputTokens: new(150000)},
		{ID: "output-only", ContextWindow: new(100000), MaxOutputTokens: new(150000)},
		{ID: "pair", ContextWindow: new(100000), MaxOutputTokens: new(150000)},
		{ID: "compatible", ContextWindow: new(300000), MaxOutputTokens: new(150000)},
	}
	want := db.LLMModels{
		{ID: "window-only", ContextWindow: new(100000)},
		{ID: "output-only", MaxOutputTokens: new(150000)},
		{ID: "pair", ContextWindow: new(100000), MaxOutputTokens: new(150000)},
		{ID: "compatible", ContextWindow: new(200000), MaxOutputTokens: new(150000)},
	}
	if got := MergeModels(saved, live, len(saved)); !reflect.DeepEqual(got, want) {
		t.Fatalf("合并后模型参数错误：%+v", got)
	}
}

type modelListTransport func(*http.Request) (*http.Response, error)

func (transport modelListTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestDeepSeekAnthropicModelsUseDocumentedListEndpoint(t *testing.T) {
	client := &http.Client{Transport: modelListTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://api.deepseek.com/models" {
			t.Fatalf("model discovery URL = %q", request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatal("missing bearer authentication")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-v4-pro"}]}`)), Header: make(http.Header)}, nil
	})}
	for _, base := range []string{"https://api.deepseek.com/anthropic", "https://api.deepseek.com/anthropic/v1/messages"} {
		ids, err := ListUpstreamModels(t.Context(), client, Upstream{BaseURL: base, APIKey: "test-key"}, config.OptionalLLMProvidersConfig{})
		if err != nil || len(ids) != 1 || ids[0].ID != "deepseek-v4-pro" {
			t.Fatalf("ListUpstreamModels() = %v, %v", ids, err)
		}
	}
}
