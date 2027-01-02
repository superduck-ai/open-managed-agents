package codesessions

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

// 鉴权失败的 401 行为（含按协议编码的 OTLP 错误体与跨 session token 绕过路径）
// 由 tests/sessions_api_test.go 的 TestCodeSessionWorkerOTLPRejectsInvalidSessionIngress 端到端覆盖。

func TestReadOTLPRequestBodyEnforcesEncodingAndExpandedLimit(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, _ = writer.Write([]byte("expanded payload"))
	_ = writer.Close()
	var compressedLarge bytes.Buffer
	writer = gzip.NewWriter(&compressedLarge)
	_, _ = writer.Write([]byte(strings.Repeat("x", 256)))
	_ = writer.Close()

	tests := []struct {
		name       string
		body       []byte
		encoding   string
		limit      int64
		want       string
		wantStatus int
	}{
		{name: "identity", body: []byte("payload"), limit: 16, want: "payload"},
		{name: "gzip", body: compressed.Bytes(), encoding: "gzip", limit: 128, want: "expanded payload"},
		{name: "expanded too large", body: compressedLarge.Bytes(), encoding: "gzip", limit: int64(len(compressedLarge.Bytes())), wantStatus: http.StatusRequestEntityTooLarge},
		{name: "unsupported", body: []byte("payload"), encoding: "br", limit: 16, wantStatus: http.StatusUnsupportedMediaType},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/otlp", bytes.NewReader(test.body))
			request.Header.Set("Content-Encoding", test.encoding)
			got, err := readOTLPRequestBody(httptest.NewRecorder(), request, test.limit)
			if test.wantStatus == 0 {
				if err != nil || string(got) != test.want {
					t.Fatalf("readOTLPRequestBody() = %q, %v", got, err)
				}
				return
			}
			var bodyError *otlpBodyError
			if err == nil || !strings.Contains(err.Error(), "OTLP") {
				t.Fatalf("readOTLPRequestBody() error = %v", err)
			}
			if !errors.As(err, &bodyError) || bodyError.statusCode != test.wantStatus {
				t.Fatalf("readOTLPRequestBody() status = %#v", bodyError)
			}
		})
	}
}

func newOTLPTestRequest(t *testing.T, codeSessionID, token string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/code/sessions/"+codeSessionID+"/worker/otlp/v1/logs", strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("code_session_id", codeSessionID)
	return request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeCtx))
}

func issueTestOTLPToken(t *testing.T, service *Service, sessionID string, workerEpoch int64) string {
	t.Helper()
	token, err := service.credentials.Issue(SessionCredentialIdentity{
		SessionID:        sessionID,
		PublicSessionID:  "sess_" + sessionID,
		AgentID:          "agent_1",
		AgentVersion:     1,
		OrganizationUUID: "11111111-1111-4111-8111-111111111111",
		WorkspaceUUID:    "22222222-2222-4222-8222-222222222222",
		WorkerEpoch:      workerEpoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestOTLPAdmissionRejectsBeforeDatabaseQuery(t *testing.T) {
	service := newTestService(t, &db.DB{})
	handler := NewHandler(config.Config{Observability: config.ObservabilityConfig{Enabled: true}}, service, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler.otlpAdmission = newOTLPAdmission(1, 1)

	release, admitted := handler.otlpAdmission.acquire("cse_busy")
	if !admitted {
		t.Fatal("failed to saturate admission gate")
	}
	defer release()

	token := issueTestOTLPToken(t, service, "cse_other", 1)
	recorder := httptest.NewRecorder()
	request := newOTLPTestRequest(t, "cse_other", token)
	_, ok := handler.admitWorkerOTLP(recorder, request, handler.otlpAdmission, true, "unavailable")
	if ok {
		t.Fatal("admitWorkerOTLP succeeded despite saturated admission gate")
	}
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After = %q, want 1", recorder.Header().Get("Retry-After"))
	}
}

type blockingOTLPSink struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingOTLPSink) forward(ctx context.Context, _ otlpProtocol, _ []byte) (otlpSinkResponse, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return otlpSinkResponse{body: []byte(`{}`)}, nil
	case <-ctx.Done():
		return otlpSinkResponse{}, ctx.Err()
	}
}

func TestOTLPSharedDBGateBoundsConcurrentQueriesAndReleasesBeforeForward(t *testing.T) {
	service := newTestService(t, &db.DB{})
	handler := NewHandler(config.Config{
		Observability: config.ObservabilityConfig{
			Enabled: true,
			OTLP:    config.ObservabilityOTLPConfig{MaxRequestBytes: 1 << 20},
		},
	}, service, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler.otlpDBTimeout = 2 * time.Second

	dbRelease := make(chan struct{})
	dbEntered := make(chan struct{}, 8)
	var activeDB atomic.Int64
	var maxConcurrentDB atomic.Int64
	var totalDBCalls atomic.Int64

	handler.authorizeOTLPClaims = func(ctx context.Context, _ SessionCredentialClaims) error {
		totalDBCalls.Add(1)
		current := activeDB.Add(1)
		for {
			prev := maxConcurrentDB.Load()
			if current <= prev || maxConcurrentDB.CompareAndSwap(prev, current) {
				break
			}
		}
		defer activeDB.Add(-1)
		select {
		case dbEntered <- struct{}{}:
		default:
		}
		select {
		case <-dbRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	handler.loadOTLPCredentialContext = func(_ context.Context, claims SessionCredentialClaims, codeSessionID string) (db.CodeSessionCredentialContext, error) {
		return db.CodeSessionCredentialContext{
			OrganizationUUID:        claims.OrganizationUUID,
			WorkspaceUUID:           claims.WorkspaceUUID,
			CodeSessionExternalID:   codeSessionID,
			PublicSessionExternalID: claims.PublicSessionID,
			AgentExternalID:         claims.AgentID,
			AgentVersion:            claims.AgentVersion,
		}, nil
	}
	sink := &blockingOTLPSink{entered: make(chan struct{}, 4), release: make(chan struct{})}
	handler.otlpSink = sink

	const burst = 20
	var statuses [burst]int
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < burst; i++ {
		sessionID := fmt.Sprintf("cse_burst_%d", i)
		token := issueTestOTLPToken(t, service, sessionID, 1)
		admission := handler.otlpAdmission
		if i%2 == 1 {
			admission = handler.traceAdmission
		}
		wg.Add(1)
		go func(idx int, sid, tok string, adm *otlpAdmission) {
			defer wg.Done()
			<-start
			rec := httptest.NewRecorder()
			req := newOTLPTestRequest(t, sid, tok)
			admitted, ok := handler.admitWorkerOTLP(rec, req, adm, true, "unavailable")
			if ok {
				statuses[idx] = http.StatusOK
				admitted.release()
			} else {
				statuses[idx] = rec.Code
			}
		}(i, sessionID, token, admission)
	}

	close(start)
	for i := 0; i < defaultOTLPDBConcurrency; i++ {
		select {
		case <-dbEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected %d concurrent DB checks to enter", defaultOTLPDBConcurrency)
		}
	}
	time.Sleep(30 * time.Millisecond)
	close(dbRelease)
	wg.Wait()

	if got := maxConcurrentDB.Load(); got > defaultOTLPDBConcurrency {
		t.Fatalf("max concurrent OTLP DB queries = %d, want <= %d", got, defaultOTLPDBConcurrency)
	}
	var rejected429 int
	for _, code := range statuses {
		if code == http.StatusTooManyRequests {
			rejected429++
		}
	}
	if rejected429 == 0 {
		t.Fatalf("expected burst excess to fail fast with 429, statuses = %v", statuses)
	}
	if got := len(handler.otlpDBAdmission); got != 0 {
		t.Fatalf("otlpDBAdmission leaked %d slots", got)
	}

	tokenFwd := issueTestOTLPToken(t, service, "cse_fwd_1", 1)
	fwdDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := newOTLPTestRequest(t, "cse_fwd_1", tokenFwd)
		req.Body = io.NopCloser(strings.NewReader(`{"resourceLogs":[]}`))
		handler.handleCodeSessionWorkerOTLP(rec, req)
		fwdDone <- rec.Code
	}()
	select {
	case <-sink.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarder did not start")
	}
	if got := len(handler.otlpDBAdmission); got != 0 {
		t.Fatalf("DB slot still held while forwarding to OpenObserve: len=%d", got)
	}
	close(sink.release)
	if code := <-fwdDone; code != http.StatusOK {
		t.Fatalf("forwarded OTLP status = %d, want 200", code)
	}
}

func TestOTLPAdmissionPreservesEpochAndAvailabilitySemantics(t *testing.T) {
	service := newTestService(t, &db.DB{})
	handler := NewHandler(config.Config{}, service, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler.otlpAdmission = newOTLPAdmission(1, 1)
	var dbCalls atomic.Int64
	handler.authorizeOTLPClaims = func(_ context.Context, claims SessionCredentialClaims) error {
		dbCalls.Add(1)
		if claims.WorkerEpoch == 1 {
			return db.ErrWorkerEpochMismatch
		}
		return nil
	}
	handler.loadOTLPCredentialContext = func(_ context.Context, claims SessionCredentialClaims, codeSessionID string) (db.CodeSessionCredentialContext, error) {
		return db.CodeSessionCredentialContext{
			OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID,
			CodeSessionExternalID: codeSessionID, PublicSessionExternalID: claims.PublicSessionID,
			AgentExternalID: claims.AgentID, AgentVersion: claims.AgentVersion,
		}, nil
	}

	t.Run("invalid token skips DB and does not consume victim admission slot", func(t *testing.T) {
		before := dbCalls.Load()
		for i := 0; i < 4; i++ {
			rec := httptest.NewRecorder()
			req := newOTLPTestRequest(t, "cse_victim", "invalid-token")
			if _, ok := handler.admitWorkerOTLP(rec, req, handler.otlpAdmission, true, "unavailable"); ok {
				t.Fatal("expected rejection")
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("code=%d, want 401", rec.Code)
			}
		}
		if dbCalls.Load() != before {
			t.Fatalf("invalid tokens triggered %d DB calls", dbCalls.Load()-before)
		}
		rec := httptest.NewRecorder()
		req := newOTLPTestRequest(t, "cse_victim", issueTestOTLPToken(t, service, "cse_victim", 2))
		admitted, ok := handler.admitWorkerOTLP(rec, req, handler.otlpAdmission, true, "unavailable")
		if !ok {
			t.Fatalf("legitimate victim request rejected after spoofed tokens: code=%d", rec.Code)
		}
		admitted.release()
	})

	t.Run("stale epoch returns 409 even when feature unavailable", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := newOTLPTestRequest(t, "cse_1", issueTestOTLPToken(t, service, "cse_1", 1))
		if _, ok := handler.admitWorkerOTLP(rec, req, handler.traceAdmission, false, "trace export is not enabled"); ok {
			t.Fatal("expected 409 rejection")
		}
		if rec.Code != http.StatusConflict {
			t.Fatalf("code=%d, want 409", rec.Code)
		}
	})

	t.Run("valid epoch returns 503 when feature unavailable", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := newOTLPTestRequest(t, "cse_2", issueTestOTLPToken(t, service, "cse_2", 2))
		if _, ok := handler.admitWorkerOTLP(rec, req, handler.traceAdmission, false, "trace export is not enabled"); ok {
			t.Fatal("expected 503 rejection")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d, want 503", rec.Code)
		}
	})

	t.Run("panic during DB check releases admission and DB semaphore slots", func(t *testing.T) {
		prevAuth := handler.authorizeOTLPClaims
		handler.authorizeOTLPClaims = func(context.Context, SessionCredentialClaims) error {
			panic("simulated db panic")
		}
		defer func() { handler.authorizeOTLPClaims = prevAuth }()
		func() {
			defer func() { _ = recover() }()
			rec := httptest.NewRecorder()
			req := newOTLPTestRequest(t, "cse_panic", issueTestOTLPToken(t, service, "cse_panic", 2))
			_, _ = handler.admitWorkerOTLP(rec, req, handler.otlpAdmission, true, "unavailable")
		}()
		if got := len(handler.otlpDBAdmission); got != 0 {
			t.Fatalf("otlpDBAdmission leaked %d slots after panic", got)
		}
		if got := len(handler.otlpAdmission.global); got != 0 {
			t.Fatalf("otlpAdmission leaked %d slots after panic", got)
		}
	})
}
