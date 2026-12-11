package agentspans

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
)

const (
	openObserveQueueSize = 4096
	customerQueueSize    = 2048
	openObserveBatchSize = 128
	openObserveFlushWait = 250 * time.Millisecond
	openObserveTimeout   = 2 * time.Second
	customerExportWindow = 5 * time.Second
	sinkDrainTimeout     = 2500 * time.Millisecond
)

type WorkspaceResolver func(ctx context.Context, organizationUUID, workspaceUUID string) (string, error)

type Sink struct {
	ooEnabled        bool
	contentCapture   bool
	ooEndpoint       string
	ooStream         string
	ooUsername       string
	ooPassword       string
	ooClient         *http.Client
	exporter         *telemetryexport.Exporter
	resolveWorkspace WorkspaceResolver
	workspaceCache   sync.Map
	ooQueue          chan Record
	custQueue        chan Record
	stopOnce         sync.Once
	stopCh           chan struct{}
	wg               sync.WaitGroup
	logger           *slog.Logger
}

func NewSink(
	cfg config.ObservabilityConfig,
	exporter *telemetryexport.Exporter,
	resolveWorkspace WorkspaceResolver,
	logger *slog.Logger,
) *Sink {
	ooEnabled := cfg.Enabled &&
		strings.TrimSpace(cfg.Backend) == config.ObservabilityBackendOpenObserve &&
		strings.TrimSpace(cfg.OpenObserve.SpansStream) != "" &&
		strings.TrimSpace(cfg.OpenObserve.BaseURL) != ""
	if !ooEnabled && exporter == nil {
		return nil
	}
	sink := &Sink{
		ooEnabled:        ooEnabled,
		contentCapture:   cfg.ContentCaptureEnabled,
		ooStream:         strings.TrimSpace(cfg.OpenObserve.SpansStream),
		ooUsername:       strings.TrimSpace(cfg.OpenObserve.Ingestion.Username),
		ooPassword:       cfg.OpenObserve.Ingestion.Password,
		exporter:         exporter,
		resolveWorkspace: resolveWorkspace,
		stopCh:           make(chan struct{}),
		logger:           logging.LoggerOrDefault(logger),
	}
	if ooEnabled {
		endpoint, err := openObserveTracesEndpoint(cfg.OpenObserve)
		if err != nil {
			sink.logger.Warn("disable agent spans OpenObserve sink", "error", err)
			sink.ooEnabled = false
		} else {
			sink.ooEndpoint = endpoint
			sink.ooClient = &http.Client{
				Timeout: openObserveTimeout,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			sink.ooQueue = make(chan Record, openObserveQueueSize)
			sink.wg.Go(sink.runOpenObserveLoop)
		}
	}
	if exporter != nil {
		sink.custQueue = make(chan Record, customerQueueSize)
		sink.wg.Go(sink.runCustomerLoop)
	}
	if !sink.ooEnabled && sink.exporter == nil {
		return nil
	}
	return sink
}

func (s *Sink) WithHTTPClient(client *http.Client) *Sink {
	if s != nil && client != nil {
		s.ooClient = client
	}
	return s
}

func (s *Sink) Emit(record Record) {
	if s == nil {
		return
	}
	select {
	case <-s.stopCh:
		return
	default:
	}
	if s.ooEnabled && s.ooQueue != nil {
		select {
		case s.ooQueue <- record:
		default:
			s.logger.Warn("drop agent span because OpenObserve queue is full", "session_id", record.Scope.SessionID, "span_name", record.Span.Name)
		}
	}
	if s.exporter != nil && s.custQueue != nil && record.Span.ExportCustomer && record.Span.Sampled {
		select {
		case s.custQueue <- record:
		default:
			s.logger.Warn("drop agent span because customer export queue is full", "session_id", record.Scope.SessionID, "span_name", record.Span.Name)
		}
	}
}

func (s *Sink) Close(ctx context.Context) {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(sinkDrainTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (s *Sink) runOpenObserveLoop() {
	batch := make([]Record, 0, openObserveBatchSize)
	timer := time.NewTimer(openObserveFlushWait)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timerRunning := false
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.sendOpenObserveBatch(batch)
		batch = batch[:0]
		if timerRunning && !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerRunning = false
	}
	for {
		select {
		case record := <-s.ooQueue:
			batch = append(batch, record)
			if len(batch) >= openObserveBatchSize {
				flush()
			} else if !timerRunning {
				timer.Reset(openObserveFlushWait)
				timerRunning = true
			}
		case <-timer.C:
			timerRunning = false
			flush()
		case <-s.stopCh:
			for {
				select {
				case record := <-s.ooQueue:
					batch = append(batch, record)
					if len(batch) >= openObserveBatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

func (s *Sink) sendOpenObserveBatch(batch []Record) {
	reqPayload := BuildOpenObserveRequest(batch, s.contentCapture, DefaultMaxContentBytes)
	body, err := proto.Marshal(reqPayload)
	if err != nil {
		s.logger.Warn("marshal agent spans OTLP payload failed", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openObserveTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.ooEndpoint, bytes.NewReader(body))
	if err != nil {
		s.logger.Warn("build OpenObserve trace request failed", "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Accept", "application/x-protobuf")
	req.Header.Set("stream-name", s.ooStream)
	req.SetBasicAuth(s.ooUsername, s.ooPassword)
	resp, err := s.ooClient.Do(req)
	if err != nil {
		s.logger.Warn("send agent spans to OpenObserve failed", "error", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		s.logger.Warn("OpenObserve rejected agent spans batch", "status", resp.StatusCode, "stream", s.ooStream)
	}
}

func (s *Sink) runCustomerLoop() {
	for {
		select {
		case record := <-s.custQueue:
			s.sendCustomerRecord(record)
		case <-s.stopCh:
			for {
				select {
				case record := <-s.custQueue:
					s.sendCustomerRecord(record)
				default:
					return
				}
			}
		}
	}
}

func (s *Sink) sendCustomerRecord(record Record) {
	payload, ok := BuildCustomerRequest(record)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), customerExportWindow)
	defer cancel()
	workspaceID := s.workspaceExternalID(ctx, record.Scope)
	source := telemetryexport.Source{
		OrganizationUUID:  record.Scope.OrganizationUUID,
		WorkspaceUUID:     record.Scope.WorkspaceUUID,
		WorkspaceID:       workspaceID,
		SessionID:         record.Scope.SessionID,
		CodeSessionID:     record.Scope.CodeSessionID,
		PrimaryThreadID:   cmp.Or(record.Scope.PrimaryThreadID, record.Scope.CodeSessionID),
		SubagentThreadIDs: record.Scope.SubagentThreadIDs,
		AgentID:           record.Scope.AgentID,
	}
	if _, err := s.exporter.Export(ctx, source, payload); err != nil {
		s.logger.WarnContext(ctx, "export agent span to telemetry destinations failed", "session_id", record.Scope.SessionID, "error", err)
	}
}

func (s *Sink) workspaceExternalID(ctx context.Context, scope Scope) string {
	if scope.WorkspaceExternalID != "" {
		return scope.WorkspaceExternalID
	}
	if scope.WorkspaceUUID == "" {
		return ""
	}
	if cached, ok := s.workspaceCache.Load(scope.WorkspaceUUID); ok {
		if id, valid := cached.(string); valid {
			return id
		}
	}
	if s.resolveWorkspace == nil || scope.OrganizationUUID == "" {
		return ""
	}
	resolved, err := s.resolveWorkspace(ctx, scope.OrganizationUUID, scope.WorkspaceUUID)
	if err != nil || resolved == "" {
		return ""
	}
	s.workspaceCache.Store(scope.WorkspaceUUID, resolved)
	return resolved
}

func openObserveTracesEndpoint(cfg config.OpenObserveConfig) (string, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"))
	if err != nil {
		return "", err
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/api/" + url.PathEscape(strings.TrimSpace(cfg.Organization)) + "/v1/traces"
	return parsed.String(), nil
}
