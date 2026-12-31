package codesessions

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
)

const runtimeTestTunnelURL = "https://oma.example/v1/mcp/tunnel_0123456789abcdef0123456789abcdef"

func TestMCPRuntimeConfigUsesTrustedInteractiveOAuthCapability(t *testing.T) {
	source := json.RawMessage(`{"mcp_config":{"interactive_oauth":true,"mcpServers":{"peer":{"type":"http","url":"https://docs.example/mcp"}}}}`)
	for _, enabled := range []bool{false, true} {
		raw, err := BuildMCPRuntimeConfig(source, MCPRuntimeIdentity{InteractiveOAuth: enabled}, runtimeMCPTestConfig())
		if err != nil {
			t.Fatal(err)
		}
		var runtime struct {
			InteractiveOAuth bool `json:"interactive_oauth"`
		}
		if err := json.Unmarshal(raw, &runtime); err != nil {
			t.Fatal(err)
		}
		if runtime.InteractiveOAuth != enabled {
			t.Fatalf("会话工具授权能力 = %v，应为 %v", runtime.InteractiveOAuth, enabled)
		}
	}
}

func TestMCPRuntimeConfigRejectsInvalidDeclarations(t *testing.T) {
	for _, source := range []string{
		`{"mcp_servers":[{"name":"bad","type":"url","url":"https://oma.example/v1/mcp/invalid/sse"}]}`,
		`{"mcp_servers":[{"name":"bad","type":"url","url":"https://oma.example/v1/mcp/tunnel_0123456789abcdef0123456789abcdef?x=1"}]}`,
		`{"mcp_servers":[{"name":"bad","url":"https://oma.example/v1/mcp/%zz"}]}`,
		`{"mcp_servers":[{"url":"https://docs.example/mcp"}]}`,
		`{"mcp_servers":[{"name":"bad"}]}`,
		`{"mcp_servers":[{"name":"same","url":"https://docs.example/one"},{"name":"same","url":"https://docs.example/two"}]}`,
		`{"mcp_config":{"mcpServers":{"bad":null}}}`,
	} {
		if _, err := BuildMCPRuntimeConfig(json.RawMessage(source), runtimeMCPTestIdentity(), runtimeMCPTestConfig()); err == nil {
			t.Fatalf("invalid declaration accepted: %s", source)
		}
	}
}

func TestMCPRuntimeConfigRequiresIdentityOnlyForTunnel(t *testing.T) {
	source := runtimeMCPTestSource("sse")
	for _, test := range []struct {
		identity MCPRuntimeIdentity
		want     error
	}{
		{MCPRuntimeIdentity{}, ErrMCPGatewayMissing},
		{MCPRuntimeIdentity{APIBaseURL: "https://gateway.example"}, ErrMCPRuntimeIdentityMissing},
		{MCPRuntimeIdentity{APIBaseURL: "https://gateway.example", CodeSessionID: "cse_test"}, ErrMCPRuntimeIdentityMissing},
	} {
		if _, err := BuildMCPRuntimeConfig(source, test.identity, runtimeMCPTestConfig()); !errors.Is(err, test.want) {
			t.Fatalf("error=%v want=%v", err, test.want)
		}
	}
	ordinary := json.RawMessage(`{"mcp_servers":[{"name":"remote","type":"url","url":"https://docs.example/sse"}]}`)
	if _, err := BuildMCPRuntimeConfig(ordinary, MCPRuntimeIdentity{}, runtimeMCPTestConfig()); err != nil {
		t.Fatal(err)
	}
}

func TestMCPRuntimeConfigSeparatesTunnelAndRemoteTransports(t *testing.T) {
	for _, channel := range []string{"main", "sse", "stdio"} {
		t.Run(channel, func(t *testing.T) {
			source := runtimeMCPTestSource(channel)
			original := append(json.RawMessage(nil), source...)
			raw, err := BuildMCPRuntimeConfig(source, runtimeMCPTestIdentity(), runtimeMCPTestConfig())
			if err != nil {
				t.Fatal(err)
			}
			servers := decodeRuntimeMCPTestDocument(t, raw)
			tunnel := servers["local"]
			if tunnel.Type != "http" || tunnel.URL != "https://gateway.example/v2/ccr-sessions/cse_test/mcp/local" || tunnel.Headers["Authorization"] != "Bearer current-token" {
				t.Fatalf("Tunnel config=%+v", tunnel)
			}
			remote := servers["remote"]
			if remote.Type != "http" || remote.URL != "https://docs.example/sse" || len(remote.Headers) != 0 {
				t.Fatalf("remote config=%+v", remote)
			}
			if !bytes.Equal(source, original) || bytes.Contains(source, []byte("current-token")) {
				t.Fatal("source modified")
			}
		})
	}
}

func TestMCPRuntimeConfigClassifiesBeforeBuilding(t *testing.T) {
	for _, test := range []struct {
		url    string
		tunnel bool
	}{
		{runtimeTestTunnelURL + "/sse", true},
		{"https://abc.tunnel.example/sse", true},
		{"https://third-party.example/v1/mcp/tunnel_0123456789abcdef0123456789abcdef/sse", false},
	} {
		raw, _ := json.Marshal(mcpServerDeclaration{URL: test.url})
		server, err := parseMCPRuntimeServer("test", raw, nil, runtimeMCPTestConfig())
		if err != nil {
			t.Fatal(err)
		}
		_, isTunnel := server.(tunnelMCPServer)
		if isTunnel != test.tunnel {
			t.Fatalf("%s classified as %T", test.url, server)
		}
	}
}

func TestSessionContextBuildsMCPFromSourceWithCurrentIdentity(t *testing.T) {
	source := runtimeMCPTestSource("sse")
	metadata, err := managedAgentCodeSessionMetadata(ManagedAgentCreateInput{Config: source})
	if err != nil {
		t.Fatal(err)
	}
	record := db.CodeSession{ExternalID: "cse_test", Metadata: metadata}
	for _, token := range []string{"first-epoch-token", "recovered-epoch-token"} {
		identity := runtimeMCPTestIdentity()
		identity.SessionIngressToken = token
		context, err := sessionContextFromCodeSession(record, identity, config.Config{Tunnel: runtimeMCPTestConfig()}, builtinToolCatalog{})
		if err != nil {
			t.Fatal(err)
		}
		direct, err := BuildMCPRuntimeConfig(source, identity, runtimeMCPTestConfig())
		if err != nil {
			t.Fatal(err)
		}
		raw := context["mcp_config"].(json.RawMessage)
		if !bytes.Equal(raw, direct) {
			t.Fatal("session_context differs from runtime builder")
		}
		servers := decodeRuntimeMCPTestDocument(t, raw)
		if servers["local"].Headers["Authorization"] != "Bearer "+token {
			t.Fatal("session_context reused stale credentials")
		}
		if strings.Contains(string(record.Metadata), token) {
			t.Fatal("runtime credential persisted")
		}
	}
}

func runtimeMCPTestSource(channel string) json.RawMessage {
	return json.RawMessage(`{"mcp_servers":[{"name":"local","type":"url","url":"` + runtimeTestTunnelURL + `/` + channel + `"},{"name":"remote","type":"url","url":"https://docs.example/sse"}]}`)
}
func runtimeMCPTestIdentity() MCPRuntimeIdentity {
	return MCPRuntimeIdentity{CodeSessionID: "cse_test", SessionIngressToken: "current-token", APIBaseURL: "https://gateway.example"}
}
func runtimeMCPTestConfig() config.TunnelConfig {
	return config.TunnelConfig{PublicBaseURL: "https://oma.example", DomainSuffix: "tunnel.example"}
}
func decodeRuntimeMCPTestDocument(t *testing.T, raw json.RawMessage) map[string]mcpClientTarget {
	t.Helper()
	var document struct {
		Servers map[string]mcpClientTarget `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	return document.Servers
}

func TestMCPRuntimeConfigAbsentDocument(t *testing.T) {
	for _, source := range []string{"", "null", "{}", `{"mcp_servers":[]}`, `{"mcp_config":null}`} {
		document, err := BuildMCPRuntimeConfig(json.RawMessage(source), MCPRuntimeIdentity{}, config.TunnelConfig{})
		if err != nil || len(document) != 0 {
			t.Fatalf("absent MCP configuration produced %s: %v", document, err)
		}
	}
}

func TestRemoteMCPURLUsesStreamableBeforeLegacyFallback(t *testing.T) {
	for _, test := range []struct{ kind, url, want string }{
		{"url", "https://owned.example/mcp/response-modes/run/sse", "http"},
		{"url", "https://owned.example/SSE/", "http"},
		{"", "https://owned.example/sse?opaque=1", "http"},
		{"http", "https://owned.example/sse", "http"},
		{"sse", "https://owned.example/opaque", "sse"},
	} {
		if got := remoteMCPTransportType(test.kind, test.url); got != test.want {
			t.Errorf("type=%q url=%q got=%q want=%q", test.kind, test.url, got, test.want)
		}
	}
}

func TestSessionContextAPIBaseURLUsesRequestOriginForBrainClaim(t *testing.T) {
	brainRecord := db.CodeSession{
		ExternalID: "cse_brain",
		Metadata:   json.RawMessage(`{"config":{"worker_transport":"` + brainWorkerTransport + `"}}`),
	}
	sandboxRecord := db.CodeSession{
		ExternalID: "cse_sandbox",
		Metadata:   json.RawMessage(`{"config":{"worker_transport":"sandbox"}}`),
	}
	fallback := "https://oma.external.example"

	internalReq := httptest.NewRequest(http.MethodGet, "http://oma-server:8080/v2/sessions/cse_brain", nil)
	if got := sessionContextAPIBaseURL(internalReq, brainRecord, fallback); got != "http://oma-server:8080" {
		t.Fatalf("brain internal origin = %q, want %q", got, "http://oma-server:8080")
	}

	proxiedReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/v2/sessions/cse_brain", nil)
	proxiedReq.Header.Set("X-Forwarded-Proto", "https")
	proxiedReq.Header.Set("X-Forwarded-Host", "oma-internal.example:8443")
	if got := sessionContextAPIBaseURL(proxiedReq, brainRecord, fallback); got != "https://oma-internal.example:8443" {
		t.Fatalf("brain forwarded origin = %q, want %q", got, "https://oma-internal.example:8443")
	}

	emptyHostReq := httptest.NewRequest(http.MethodGet, "/v2/sessions/cse_brain", nil)
	emptyHostReq.Host = ""
	if got := sessionContextAPIBaseURL(emptyHostReq, brainRecord, fallback); got != fallback {
		t.Fatalf("brain empty host fallback = %q, want %q", got, fallback)
	}

	malformedForwardedReq := httptest.NewRequest(http.MethodGet, "/v2/sessions/cse_brain", nil)
	malformedForwardedReq.Host = ""
	malformedForwardedReq.Header.Set("X-Forwarded-Host", ", ")
	if got := sessionContextAPIBaseURL(malformedForwardedReq, brainRecord, fallback); got != fallback {
		t.Fatalf("brain malformed forwarded host fallback = %q, want %q", got, fallback)
	}

	if got := sessionContextAPIBaseURL(internalReq, sandboxRecord, fallback); got != fallback {
		t.Fatalf("sandbox transport base URL = %q, want %q", got, fallback)
	}

	source := json.RawMessage(`{"worker_transport":"` + brainWorkerTransport + `","mcp_servers":[{"name":"local","type":"url","url":"` + runtimeTestTunnelURL + `/sse"}]}`)
	metadata, err := managedAgentCodeSessionMetadata(ManagedAgentCreateInput{Config: source})
	if err != nil {
		t.Fatal(err)
	}
	record := db.CodeSession{ExternalID: "cse_brain", Metadata: metadata}
	sessionCtx, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{
		CodeSessionID:       record.ExternalID,
		SessionIngressToken: "current-token",
		APIBaseURL:          sessionContextAPIBaseURL(internalReq, record, fallback),
	}, config.Config{Tunnel: runtimeMCPTestConfig()}, builtinToolCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	servers := decodeRuntimeMCPTestDocument(t, sessionCtx["mcp_config"].(json.RawMessage))
	wantURL := "http://oma-server:8080/v2/ccr-sessions/cse_brain/mcp/local"
	if servers["local"].URL != wantURL {
		t.Fatalf("brain tunnel url = %q, want %q", servers["local"].URL, wantURL)
	}
}

func TestSessionMCPConfigFailureMapsDeterministicErrorsToInvalidArgument(t *testing.T) {
	malformedSource := json.RawMessage(`{"mcp_servers":[{"name":"bad","type":"url","url":"https://oma.example/v1/mcp/tunnel_0123456789abcdef0123456789abcdef?x=1"}]}`)
	_, malformedErr := BuildMCPRuntimeConfig(malformedSource, runtimeMCPTestIdentity(), runtimeMCPTestConfig())
	if !errors.Is(malformedErr, tunnels.ErrInvalidTarget) {
		t.Fatalf("malformed tunnel error = %v, want ErrInvalidTarget", malformedErr)
	}

	for _, tc := range []struct {
		name     string
		cause    error
		wantKind apperr.Kind
	}{
		{name: "malformed tunnel target", cause: malformedErr, wantKind: apperr.InvalidArgument},
		{name: "invalid declaration", cause: ErrMCPDeclarationInvalid, wantKind: apperr.InvalidArgument},
		{name: "missing runtime identity", cause: ErrMCPRuntimeIdentityMissing, wantKind: apperr.Internal},
		{name: "missing gateway base URL", cause: ErrMCPGatewayMissing, wantKind: apperr.Internal},
		{name: "unexpected storage failure", cause: errors.New("db unavailable"), wantKind: apperr.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appErr, ok := errors.AsType[*apperr.Error](sessionMCPConfigFailure(tc.cause))
			if !ok {
				t.Fatalf("expected *apperr.Error")
			}
			if appErr.Kind != tc.wantKind {
				t.Fatalf("error kind = %v, want %v", appErr.Kind, tc.wantKind)
			}
		})
	}
}
