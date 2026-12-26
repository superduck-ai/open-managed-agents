package mcpclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	headerNotForwarded             = "X-Oma-Mcp-Not-Forwarded"
	headerRuntimeThread            = "X-OMA-Session-Thread-ID"
	clientName                     = "oma-harness-worker"
	maxToolPages                   = 20
	maxErrorSnippetSize            = 4096
	defaultSessionCloseTimeout     = 3 * time.Second
	MaxAttributedInstructionsBytes = 32 * 1024
)

type DiscoveryRequest struct {
	ServerName   string
	ServerURL    string
	ServerPrefix string
	Headers      map[string]string
	CloseTimeout time.Duration
}

type DiscoveredTool struct {
	Name        string
	RemoteName  string
	Description string
	InputSchema json.RawMessage
	ReadOnly    bool
}

type DiscoveryResult struct {
	Status       string
	Tools        []DiscoveredTool
	Instructions string
	ErrorCode    string
	ErrorMessage string
}

type CallRequest struct {
	ServerURL      string
	Headers        map[string]string
	RemoteToolName string
	Arguments      json.RawMessage
	CloseTimeout   time.Duration
	TraceParent    string
	TraceState     string
}

type CallOutcome struct {
	State        string
	Result       json.RawMessage
	ErrorMessage string
}

type httpStatusError struct {
	StatusCode   int
	NotForwarded bool
	Body         string
}

func (e *httpStatusError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

type statusRoundTripper struct {
	base         http.RoundTripper
	headers      map[string]string
	closeTimeout time.Duration
}

func (t *statusRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCtx := req.Context()
	if req.Method == http.MethodDelete {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(reqCtx, cmp.Or(t.closeTimeout, defaultSessionCloseTimeout))
		defer cancel()
	}
	out := req.Clone(reqCtx)
	for k, v := range t.headers {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, headerRuntimeThread) || strings.EqualFold(k, sessioncontract.HeaderHarnessMCPCallID) {
			continue
		}
		if out.Header.Get(k) == "" {
			out.Header.Set(k, v)
		}
	}
	resp, err := t.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if req.Method == http.MethodDelete {
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorSnippetSize))
			_ = resp.Body.Close()
			resp.Body = http.NoBody
		}
		return resp, nil
	}
	if resp.StatusCode >= http.StatusBadRequest {
		var bodyText string
		if resp.Body != nil {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorSnippetSize))
			bodyText = strings.TrimSpace(string(snippet))
			_ = resp.Body.Close()
		}
		return nil, &httpStatusError{
			StatusCode:   resp.StatusCode,
			NotForwarded: strings.EqualFold(resp.Header.Get(headerNotForwarded), "true"),
			Body:         bodyText,
		}
	}
	return resp, nil
}

func connectSession(ctx context.Context, base http.RoundTripper, serverURL string, headers map[string]string, closeTimeout time.Duration, onDelta func([]byte)) (*mcp.ClientSession, error) {
	if base == nil {
		base = http.DefaultTransport
	}
	opts := &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}
	if onDelta != nil {
		opts.ProgressNotificationHandler = func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			if req != nil && req.Params != nil {
				if encoded, err := json.Marshal(req.Params); err == nil {
					onDelta(encoded)
				}
			}
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: "1.0.0"}, opts)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: serverURL, MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{
			Transport:     &statusRoundTripper{base: base, headers: headers, closeTimeout: closeTimeout},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil)
}

func attributedInstructionsBytes(serverName, instructions string) int {
	if serverName == "" {
		return len(instructions)
	}
	return len("### MCP server: ") + len(serverName) + len("\n\n") + len(instructions)
}

func extractDiscoveryInstructions(session *mcp.ClientSession, serverName string) (string, *DiscoveryResult) {
	initRes := session.InitializeResult()
	if initRes == nil {
		return "", nil
	}
	cleaned := strings.ReplaceAll(initRes.Instructions, "\x00", "")
	trimmed := strings.TrimRightFunc(cleaned, unicode.IsSpace)
	if strings.TrimSpace(trimmed) == "" {
		return "", nil
	}
	if attributedInstructionsBytes(serverName, trimmed) > MaxAttributedInstructionsBytes {
		return "", &DiscoveryResult{
			Status:       db.HarnessMCPCatalogConnectionFailed,
			ErrorCode:    "mcp_instructions_too_large",
			ErrorMessage: fmt.Sprintf("mcp server instructions exceed %d bytes", MaxAttributedInstructionsBytes),
		}
	}
	return trimmed, nil
}

func Discover(ctx context.Context, transport http.RoundTripper, req DiscoveryRequest) DiscoveryResult {
	session, err := connectSession(ctx, transport, req.ServerURL, req.Headers, req.CloseTimeout, nil)
	if err != nil {
		return classifyDiscoveryError(err)
	}
	defer func() { _ = session.Close() }()

	instructions, instrErr := extractDiscoveryInstructions(session, req.ServerName)
	if instrErr != nil {
		return *instrErr
	}

	tools, seen, cursor := make([]DiscoveredTool, 0), make(map[string]struct{}), ""
	for range maxToolPages {
		res, listErr := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if listErr != nil {
			return classifyDiscoveryError(listErr)
		}
		for _, item := range res.Tools {
			if item == nil || item.Name == "" {
				return classifyDiscoveryError(errors.New("mcp server returned tool without name"))
			}
			if _, dup := seen[item.Name]; dup {
				return classifyDiscoveryError(fmt.Errorf("duplicate mcp tool name %q", item.Name))
			}
			seen[item.Name] = struct{}{}
			schema := json.RawMessage(`{"type":"object","properties":{}}`)
			if item.InputSchema != nil {
				raw, marshalErr := json.Marshal(item.InputSchema)
				if marshalErr != nil {
					return classifyDiscoveryError(fmt.Errorf("marshal schema for tool %q: %w", item.Name, marshalErr))
				}
				if len(raw) > 0 && string(raw) != "null" {
					schema = raw
				}
			}
			tools = append(tools, DiscoveredTool{
				Name: "mcp__" + req.ServerPrefix + "__" + item.Name, RemoteName: item.Name,
				Description: item.Description, InputSchema: schema,
				ReadOnly: item.Annotations != nil && item.Annotations.ReadOnlyHint,
			})
		}
		if res.NextCursor == "" {
			return DiscoveryResult{Status: db.HarnessMCPCatalogReady, Tools: tools, Instructions: instructions}
		}
		cursor = res.NextCursor
	}
	return classifyDiscoveryError(fmt.Errorf("mcp tool list exceeded %d pages", maxToolPages))
}

func CallTool(ctx context.Context, transport http.RoundTripper, req CallRequest, onDelta func([]byte)) CallOutcome {
	session, err := connectSession(ctx, transport, req.ServerURL, req.Headers, req.CloseTimeout, onDelta)
	if err != nil {
		return classifyCallError(ctx, err)
	}
	defer func() { _ = session.Close() }()

	args := json.RawMessage(`{}`)
	if trimmed := bytes.TrimSpace(req.Arguments); len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		args = req.Arguments
	}
	params := &mcp.CallToolParams{Name: req.RemoteToolName, Arguments: args}
	if onDelta != nil || req.TraceParent != "" {
		meta := mcp.Meta{}
		if onDelta != nil {
			meta["progressToken"] = uuid.NewString()
		}
		if req.TraceParent != "" {
			meta["traceparent"] = req.TraceParent
			if req.TraceState != "" {
				meta["tracestate"] = req.TraceState
			}
		}
		params.Meta = meta
	}
	res, err := session.CallTool(ctx, params)
	if err != nil {
		outcome := classifyCallError(ctx, err)
		if outcome.State == db.HarnessMCPCallStateConnectionFailed {
			outcome.ErrorMessage = "Remote tool outcome is unknown. Verify external state before repeating operations with side effects. " + outcome.ErrorMessage
		}
		return outcome
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return CallOutcome{State: db.HarnessMCPCallStateFailed, ErrorMessage: fmt.Sprintf("marshal mcp tool result: %v", err)}
	}
	return CallOutcome{State: db.HarnessMCPCallStateSucceeded, Result: raw}
}

func classifyDiscoveryError(err error) DiscoveryResult {
	var httpErr *httpStatusError
	if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden) {
		return DiscoveryResult{Status: db.HarnessMCPCatalogAuthFailed, ErrorCode: "mcp_authentication_failed_error", ErrorMessage: httpErr.Error()}
	}
	return DiscoveryResult{Status: db.HarnessMCPCatalogConnectionFailed, ErrorCode: "mcp_connection_failed_error", ErrorMessage: err.Error()}
}

func classifyCallError(ctx context.Context, err error) CallOutcome {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return CallOutcome{State: db.HarnessMCPCallStateExpired}
		}
		return CallOutcome{State: db.HarnessMCPCallStateCancelled, ErrorMessage: "Tool call interrupted."}
	}
	var httpErr *httpStatusError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden {
			return CallOutcome{State: db.HarnessMCPCallStateAuthFailed, ErrorMessage: httpErr.Error()}
		}
		if httpErr.NotForwarded {
			return CallOutcome{State: db.HarnessMCPCallStateFailed, ErrorMessage: "MCP tool call was not executed: " + httpErr.Error()}
		}
		return CallOutcome{State: db.HarnessMCPCallStateConnectionFailed, ErrorMessage: httpErr.Error()}
	}
	var networkErr *url.Error
	if errors.As(err, &networkErr) {
		return CallOutcome{State: db.HarnessMCPCallStateConnectionFailed, ErrorMessage: networkErr.Err.Error()}
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return CallOutcome{State: db.HarnessMCPCallStateFailed, ErrorMessage: rpcErr.Message}
	}
	return CallOutcome{State: db.HarnessMCPCallStateConnectionFailed, ErrorMessage: err.Error()}
}
