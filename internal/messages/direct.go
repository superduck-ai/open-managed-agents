package messages

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/metering"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type UpstreamResolverFunc func(ctx context.Context, scope DirectScope, modelID string) (llmproviders.Upstream, error)

type DirectScope struct {
	Lease                   db.HarnessTurnLease
	OrganizationUUID        string
	WorkspaceUUID           string
	PublicSessionUUID       string
	PublicSessionExternalID string
	CodeSessionExternalID   string
	SelectedModel           *llmproviders.CatalogModel
	OnStart                 func(ctx context.Context, qualifiedModelID string, attempt *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error)
}

type DirectExecutor struct {
	prompts     *promptHistory
	ledger      TokenLedger
	calculator  *billing.Calculator
	fileObjects storage.ObjectStore
	database    *db.DB
	secrets     *secrets.Service
	resolver    UpstreamResolverFunc
	client      *http.Client
	logger      *slog.Logger
}

func NewDirectExecutor(database *db.DB, secretService *secrets.Service, logger *slog.Logger) *DirectExecutor {
	return &DirectExecutor{
		prompts:  newPromptHistory(),
		database: database,
		secrets:  secretService,
		client:   llmproviders.NewHTTPClient(0),
		logger:   logging.LoggerOrDefault(logger),
	}
}

func (e *DirectExecutor) WithMetering(calculator *billing.Calculator) *DirectExecutor {
	e.calculator = calculator
	e.client.Transport = &metering.Transport{
		Base:       e.client.Transport,
		Store:      e.database,
		Calculator: calculator,
		Source:     "harness_worker",
		Logger:     e.logger,
	}
	return e
}

func (e *DirectExecutor) WithFileStore(objects storage.ObjectStore) *DirectExecutor {
	e.fileObjects = objects
	return e
}

func (e *DirectExecutor) WithUpstreamResolver(resolver UpstreamResolverFunc) *DirectExecutor {
	e.resolver = resolver
	return e
}

type DirectCall struct {
	mu          sync.Mutex
	started     bool
	observation *responseObservation
}

func (c *DirectCall) Started() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started
}

func (c *DirectCall) Facts() (codesessions.HarnessModelFacts, bool) {
	if c == nil {
		return codesessions.HarnessModelFacts{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.observation == nil {
		return codesessions.HarnessModelFacts{}, false
	}
	c.observation.finish()
	var firstTokenAt time.Time
	if !c.observation.firstTokenAt.IsZero() {
		firstTokenAt = c.observation.firstTokenAt.UTC().Truncate(time.Microsecond)
	}
	return codesessions.HarnessModelFacts{
		StartedAt:         c.observation.startedAt,
		FirstTokenAt:      firstTokenAt,
		EndedAt:           c.observation.result.EndedAt,
		Usage:             c.observation.result.Usage,
		ProviderCost:      c.observation.result.ProviderCost,
		UpstreamRequestID: c.observation.result.UpstreamRequestID,
		ErrorType:         c.observation.result.ErrorType,
	}, true
}

func (e *DirectExecutor) NewClient(scope DirectScope) (*http.Client, *DirectCall) {
	call := &DirectCall{}
	transport := &directRoundTripper{
		executor: e,
		scope:    scope,
		state:    call,
	}
	if e.ledger != nil {
		transport.operation = uuid.NewString()
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, call
}

type directRoundTripper struct {
	operation string
	executor  *DirectExecutor
	scope     DirectScope
	state     *DirectCall
}

func (t *directRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	backend, path := directBackendAndPath(req.URL.Path)
	modelID, body, err := readDirectRequestBody(req.Body)
	if err != nil {
		return nil, err
	}
	upstream, err := t.executor.resolveUpstream(req.Context(), t.scope, modelID)
	if err != nil {
		return nil, err
	}
	principal := t.scope.principal()
	telemetryCall := startModelCall(req.Context(), principal, modelID)
	ctx := telemetryCall.ctx
	if err := upstream.RequireBackend(backend); err != nil {
		telemetryCall.failBeforeProxy("backend_mismatch")
		telemetryCall.end()
		return nil, err
	}
	body, err = t.executor.preparePayload(ctx, backend, principal, body, upstream.ModelID)
	if err != nil {
		telemetryCall.failBeforeProxy("invalid_request")
		telemetryCall.end()
		return nil, err
	}
	rawQuery := ""
	if req.URL != nil {
		rawQuery = req.URL.RawQuery
	}
	upstreamReq, err := buildDirectUpstreamRequest(ctx, req.Header, backend, upstream, path, rawQuery, body)
	if err != nil {
		telemetryCall.failBeforeProxy("build_request")
		telemetryCall.end()
		return nil, err
	}
	attempt := t.newTokenAttempt(upstream.QualifiedModelID)
	modelReq, err := t.beginTurn(ctx, upstream.QualifiedModelID, attempt)
	if err != nil {
		if errors.Is(err, db.ErrSessionBudgetReached) {
			telemetryCall.failBeforeProxy("budget_reached")
		} else {
			telemetryCall.failBeforeProxy("begin_model_request")
		}
		telemetryCall.end()
		return nil, err
	}
	t.observePrompt(telemetryCall, body, backend, upstream.QualifiedModelID, attempt)
	return t.sendUpstream(ctx, upstreamReq, backend, attempt, modelReq, telemetryCall)
}

func directBackendAndPath(requestPath string) (string, string) {
	if strings.HasSuffix(requestPath, "/chat/completions") {
		return llmproviders.ChatCompletions, "/v1/chat/completions"
	}
	return llmproviders.Messages, "/v1/messages"
}

func readDirectRequestBody(body io.ReadCloser) (string, []byte, error) {
	if body == nil {
		return "", nil, errors.New("request body is required")
	}
	defer body.Close()
	limited := io.LimitReader(body, llmproviders.MaxMessagesRequestBodyBytes+1)
	buffered, err := io.ReadAll(limited)
	if err != nil {
		return "", nil, err
	}
	if int64(len(buffered)) > llmproviders.MaxMessagesRequestBodyBytes {
		return "", nil, errors.New("request body exceeds maximum size")
	}
	modelID, err := llmproviders.MessageRequestModel(buffered)
	if err != nil {
		return "", nil, err
	}
	return modelID, buffered, nil
}

func (s DirectScope) principal() auth.Principal {
	return auth.Principal{
		OrganizationUUID:        s.OrganizationUUID,
		WorkspaceUUID:           s.WorkspaceUUID,
		PublicSessionUUID:       s.PublicSessionUUID,
		PublicSessionExternalID: s.PublicSessionExternalID,
		CodeSessionExternalID:   s.CodeSessionExternalID,
	}
}

func (e *DirectExecutor) resolveUpstream(ctx context.Context, scope DirectScope, modelID string) (llmproviders.Upstream, error) {
	if e.resolver != nil {
		return e.resolver(ctx, scope, modelID)
	}
	if scope.SelectedModel != nil && scope.SelectedModel.QualifiedModelID() == modelID {
		return llmproviders.OpenCatalogModel(ctx, e.secrets, *scope.SelectedModel)
	}
	return llmproviders.Resolve(ctx, e.database, e.secrets, scope.OrganizationUUID, modelID)
}

func (e *DirectExecutor) preparePayload(ctx context.Context, backend string, principal auth.Principal, body []byte, upstreamModelID string) ([]byte, error) {
	if backend == llmproviders.Messages {
		resolved, fileErr := resolvePrincipalFileReferences(ctx, e.database, e.fileObjects, principal, body)
		if fileErr != nil {
			return nil, errors.New(fileErr.Message)
		}
		body = resolved
	} else if err := validateChatRequest(body); err != nil {
		return nil, err
	}
	return llmproviders.ReplaceRequestModel(body, upstreamModelID)
}

func buildDirectUpstreamRequest(ctx context.Context, headers http.Header, backend string, upstream llmproviders.Upstream, path, rawQuery string, body []byte) (*http.Request, error) {
	target, err := llmproviders.Endpoint(upstream.BaseURL, path, rawQuery)
	if err != nil {
		return nil, fmt.Errorf("build direct upstream endpoint: %w", err)
	}
	upstreamReq, err := http.NewRequestWithContext(metering.WithModel(ctx, upstream.QualifiedModelID), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	upstreamReq.ContentLength = int64(len(body))
	upstreamReq.Header = sanitizedRequestHeaders(headers)
	upstreamReq.Header.Del("Accept-Encoding")
	if backend == llmproviders.ChatCompletions {
		upstream.ApplyHeaders(upstreamReq.Header)
	} else {
		llmproviders.ApplyAPIKey(upstreamReq.Header, upstream.APIKey)
	}
	return upstreamReq, nil
}

func (t *directRoundTripper) beginTurn(ctx context.Context, qualifiedModelID string, attempt *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
	var modelReq *codesessions.ModelRequest
	if t.scope.OnStart != nil {
		var err error
		modelReq, err = t.scope.OnStart(ctx, qualifiedModelID, attempt)
		if err != nil {
			return nil, err
		}
	}
	if modelReq == nil {
		modelReq = &codesessions.ModelRequest{
			CodeSessionID: cmp.Or(t.scope.CodeSessionExternalID, "direct"),
		}
	}
	t.state.mu.Lock()
	t.state.started = true
	t.state.mu.Unlock()
	return modelReq, nil
}

func (t *directRoundTripper) sendUpstream(ctx context.Context, upstreamReq *http.Request, backend string, attempt *db.HarnessLLMAttempt, modelReq *codesessions.ModelRequest, telemetryCall *modelCall) (*http.Response, error) {
	observation := &responseObservation{
		startedAt: time.Now().UTC().Truncate(time.Microsecond),
		request:   modelReq,
	}
	if backend == llmproviders.ChatCompletions {
		observation.chat = &chatObservation{}
	}
	telemetryCall.observation = observation
	t.state.mu.Lock()
	t.state.observation = observation
	t.state.mu.Unlock()

	settle := t.armTokenAttempt(ctx, observation, attempt)
	endCall := sync.OnceFunc(func() {
		telemetryCall.end()
		if settle != nil {
			settle()
		}
	})
	response, err := t.executor.client.Do(upstreamReq)
	if err != nil {
		t.state.mu.Lock()
		if ctx.Err() != nil {
			observation.result.ErrorType = "cancelled"
		} else {
			observation.result.ErrorType = "transport_error"
		}
		observation.result.EndedAt = time.Now().UTC().Truncate(time.Microsecond)
		t.state.mu.Unlock()
		endCall()
		return nil, err
	}
	telemetryCall.received(response.StatusCode)
	observation.result.UpstreamRequestID = cmp.Or(response.Header.Get("Request-Id"), response.Header.Get("X-Request-Id"))
	observation.streaming = strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream")
	if response.StatusCode >= http.StatusBadRequest {
		observation.result.ErrorType = "http_error"
	}
	response.Body = &directObservedBody{
		ctx:         ctx,
		ReadCloser:  response.Body,
		state:       t.state,
		observation: observation,
		endCall:     endCall,
	}
	return response, nil
}

type directObservedBody struct {
	closeOnce sync.Once
	closeErr  error
	ctx       context.Context
	io.ReadCloser
	state       *DirectCall
	observation *responseObservation
	endCall     func()
}

func (b *directObservedBody) Read(data []byte) (int, error) {
	n, err := b.ReadCloser.Read(data)
	if n > 0 {
		b.state.mu.Lock()
		_, _ = b.observation.Write(data[:n])
		b.state.mu.Unlock()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.state.mu.Lock()
		if b.observation.result.ErrorType == "" {
			if b.ctx.Err() != nil {
				b.observation.result.ErrorType = "cancelled"
			} else {
				b.observation.result.ErrorType = "stream_error"
			}
		}
		b.state.mu.Unlock()
	}
	return n, err
}

func (b *directObservedBody) Close() error {
	b.closeOnce.Do(b.closeResponse)
	return b.closeErr
}

func (b *directObservedBody) closeResponse() {
	if b.ctx != nil && b.ctx.Err() == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(b, 64<<10))
	}
	b.closeErr = b.ReadCloser.Close()
	b.state.mu.Lock()
	b.observation.finish()
	b.state.mu.Unlock()
	if b.endCall != nil {
		b.endCall()
	}
}
