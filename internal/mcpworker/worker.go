package mcpworker

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/mcpclient"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/tracecontext"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
)

const (
	defaultConcurrency   = 16
	defaultDrainTimeout  = 20 * time.Second
	defaultLeaseInterval = 5 * time.Second
	workerLeaseDuration  = 15 * time.Second
	retryStartDelay      = 2 * time.Second
	defaultCallTimeout   = 185 * time.Second
	spillWriteTimeout    = 5 * time.Second
	dbWriteTimeout       = 8 * time.Second
	headerRuntimeThread  = "X-OMA-Session-Thread-ID"
)

type Options struct {
	WorkerUUID    string
	APIURL        string
	WorkerToken   string
	TunnelConfig  config.TunnelConfig
	Concurrency   int
	DrainTimeout  time.Duration
	LeaseInterval time.Duration
	SpillTimeout  time.Duration
	HTTPClient    *http.Client
	Attachments   codesessions.SessionAttachmentStore
	StatusTracker *harnessworker.StatusTracker
	Logger        *slog.Logger
}

type Worker struct {
	workerUUID    string
	database      *db.DB
	queue         *harnessworker.Queue
	apiURL        string
	workerToken   string
	tunnelConfig  config.TunnelConfig
	concurrency   int
	drainTimeout  time.Duration
	leaseInterval time.Duration
	spillTimeout  time.Duration
	httpClient    *http.Client
	attachments   codesessions.SessionAttachmentStore
	status        *harnessworker.StatusTracker
	logger        *slog.Logger
	mu            sync.Mutex
	inFlight      map[string]context.CancelFunc
}

func New(database *db.DB, queue *harnessworker.Queue, opts Options) *Worker {
	workerUUID := opts.WorkerUUID
	if _, err := uuid.Parse(workerUUID); err != nil {
		workerUUID = uuid.NewString()
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Worker{
		workerUUID:    workerUUID,
		database:      database,
		queue:         queue,
		apiURL:        strings.TrimRight(opts.APIURL, "/"),
		workerToken:   opts.WorkerToken,
		tunnelConfig:  opts.TunnelConfig,
		concurrency:   cmp.Or(opts.Concurrency, defaultConcurrency),
		drainTimeout:  cmp.Or(opts.DrainTimeout, defaultDrainTimeout),
		leaseInterval: cmp.Or(opts.LeaseInterval, defaultLeaseInterval),
		spillTimeout:  cmp.Or(opts.SpillTimeout, spillWriteTimeout),
		httpClient:    httpClient,
		attachments:   opts.Attachments,
		status:        opts.StatusTracker,
		logger:        logging.LoggerOrDefault(opts.Logger),
		inFlight:      make(map[string]context.CancelFunc),
	}
}

func (w *Worker) WorkerUUID() string {
	return w.workerUUID
}

func (w *Worker) Serve(ctx context.Context) error {
	acceptCtx, stopAccept := context.WithCancel(context.Background())
	defer stopAccept()
	drainCtx, cancelDrain := context.WithCancel(context.Background())
	defer cancelDrain()

	leaseCtx, stopLease := context.WithCancel(context.Background())
	leaseDone := make(chan struct{})
	go w.workerLeaseLoop(leaseCtx, leaseDone)
	defer func() {
		stopLease()
		<-leaseDone
		w.releaseWorkerLease()
	}()

	var wg sync.WaitGroup
	wg.Go(func() {
		w.queue.ConsumeMCPToolExecutions(acceptCtx, w.concurrency, w.logger, func(_ context.Context, exec db.HarnessToolExecution, ackNow func()) codesessions.HarnessToolEventDecision {
			return w.handleExecution(drainCtx, exec, ackNow)
		})
	})

	<-ctx.Done()
	w.logger.InfoContext(drainCtx, "mcp worker draining in-flight calls", "worker_uuid", w.workerUUID, "drain_timeout", w.drainTimeout)
	stopAccept()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(w.drainTimeout):
		w.logger.WarnContext(drainCtx, "mcp worker drain timeout reached, cancelling remaining calls", "worker_uuid", w.workerUUID)
		cancelDrain()
		<-done
	}
	return nil
}

func (w *Worker) workerLeaseLoop(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(w.leaseInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.syncWorkerLease(ctx); err != nil && ctx.Err() == nil {
				w.logger.WarnContext(ctx, "harness mcp worker lease renewal failed", "worker_uuid", w.workerUUID, "error", err)
			}
		}
	}
}

func (w *Worker) syncWorkerLease(ctx context.Context) error {
	w.mu.Lock()
	if len(w.inFlight) == 0 {
		w.mu.Unlock()
		return nil
	}
	preExisting := make([]string, 0, len(w.inFlight))
	for id := range w.inFlight {
		preExisting = append(preExisting, id)
	}
	w.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, dbWriteTimeout)
	defer cancel()
	activeIDs, err := w.database.RenewHarnessMCPWorkerLease(reqCtx, w.workerUUID, time.Now().UTC().Add(workerLeaseDuration))
	if err != nil {
		return err
	}
	active := make(map[string]struct{}, len(activeIDs))
	for _, id := range activeIDs {
		active[id] = struct{}{}
	}
	w.cancelInactiveCalls(preExisting, active)
	return nil
}

func (w *Worker) releaseWorkerLease() {
	reqCtx, cancel := context.WithTimeout(context.Background(), dbWriteTimeout)
	defer cancel()
	expired, err := w.database.ReleaseHarnessMCPWorkerLease(reqCtx, w.workerUUID)
	if err != nil {
		w.logger.WarnContext(reqCtx, "release harness mcp worker lease failed", "worker_uuid", w.workerUUID, "error", err)
		return
	}
	for _, call := range expired {
		w.publishToolEvent(reqCtx, call)
	}
}

func (w *Worker) cancelInactiveCalls(preExisting []string, active map[string]struct{}) {
	var cancels []context.CancelFunc
	w.mu.Lock()
	for _, id := range preExisting {
		if _, ok := active[id]; !ok {
			if cancel, stillInFlight := w.inFlight[id]; stillInFlight {
				cancels = append(cancels, cancel)
			}
		}
	}
	w.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (w *Worker) handleExecution(ctx context.Context, exec db.HarnessToolExecution, ackNow func()) codesessions.HarnessToolEventDecision {
	if exec.Pool != sessioncontract.HarnessToolPoolMCP {
		ackNow()
		return codesessions.HarnessToolEventDecision{}
	}
	watcher, watchErr := w.queue.WatchControl(ctx, exec.Turn.SessionUUID, w.logger)
	if watchErr != nil {
		w.logger.WarnContext(ctx, "harness mcp control subscription failed", "session_uuid", exec.Turn.SessionUUID, "tool_uuid", exec.ToolUUID, "error", watchErr)
	}
	defer watcher.Close()

	inspection, err := w.database.InspectHarnessToolExecution(ctx, exec.Turn, exec.ToolUUID, exec.DispatchAttempt)
	if err != nil {
		return codesessions.HarnessToolEventDecision{Retry: true, Delay: retryStartDelay}
	}
	if inspection.Status != db.HarnessToolExecutionReady || inspection.Execution.Pool != sessioncontract.HarnessToolPoolMCP {
		ackNow()
		return codesessions.HarnessToolEventDecision{}
	}
	item := inspection.Execution
	snapshot, found, err := w.loadExecutionSnapshot(ctx, item)
	if err != nil {
		return codesessions.HarnessToolEventDecision{Retry: true, Delay: retryStartDelay}
	}
	if !found {
		ackNow()
		return codesessions.HarnessToolEventDecision{}
	}
	target, allowed, err := codesessions.ResolveHarnessMCPExecutionTarget(snapshot, item.ToolName, item.Decision, item.Arguments)
	if err != nil {
		return codesessions.HarnessToolEventDecision{Retry: true, Delay: retryStartDelay}
	}
	if !allowed {
		updated, failErr := w.database.FailQueuedHarnessMCPToolCall(ctx, item.Turn, item.ToolUUID, codesessions.HarnessMCPDeniedToolText)
		if failErr != nil {
			return codesessions.HarnessToolEventDecision{Retry: true, Delay: retryStartDelay}
		}
		ackNow()
		if updated {
			w.publishToolEvent(ctx, mcpCallFromExecution(item, "", db.HarnessMCPCallStateFailed))
		}
		return codesessions.HarnessToolEventDecision{}
	}
	now := time.Now().UTC()
	status, err := w.database.DispatchHarnessMCPToolCall(ctx, db.HarnessMCPToolCallSubmission{
		Turn: item.Turn, ToolUUID: item.ToolUUID, ServerName: target.ServerName, WorkerUUID: w.workerUUID,
		LeaseExpiresAt: now.Add(workerLeaseDuration), DeadlineAt: now.Add(defaultCallTimeout),
	})
	if err != nil {
		return codesessions.HarnessToolEventDecision{Retry: true, Delay: retryStartDelay}
	}
	ackNow()
	if status != db.HarnessToolExecutionReady {
		return codesessions.HarnessToolEventDecision{}
	}
	w.runStartedCall(ctx, item, target, watcher, watchErr == nil, codesessions.HarnessSnapshotCanReadSpill(snapshot))
	return codesessions.HarnessToolEventDecision{}
}

func (w *Worker) loadExecutionSnapshot(ctx context.Context, item db.HarnessToolExecution) (json.RawMessage, bool, error) {
	code, found, err := w.database.GetScopedCodeSessionByUUID(ctx, item.Turn.OrganizationUUID, item.Turn.WorkspaceUUID, item.CodeSessionUUID)
	if err != nil || !found {
		return nil, false, err
	}
	if item.ThreadExternalID != "" {
		thread, err := w.database.GetSessionThread(ctx, code.WorkspaceUUID, code.SessionExternalID, item.ThreadExternalID)
		return thread.AgentSnapshot, err == nil, err
	}
	session, found, err := w.database.GetSessionByUUID(ctx, code.WorkspaceUUID, code.SessionUUID)
	if err != nil || !found || session.OrganizationUUID != code.OrganizationUUID {
		return nil, false, err
	}
	return session.AgentSnapshot, true, nil
}

func (w *Worker) runStartedCall(ctx context.Context, item db.HarnessToolExecution, target codesessions.HarnessMCPExecutionTarget, watcher *harnessworker.ControlWatcher, hasWatcher, canSpill bool) {
	startedAt := time.Now()
	callCtx, callCancel := context.WithTimeout(ctx, defaultCallTimeout)
	defer callCancel()

	w.mu.Lock()
	w.inFlight[item.ToolUUID] = callCancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.inFlight, item.ToolUUID)
		w.mu.Unlock()
	}()
	w.status.RecordMCPStart(item.ToolUUID, item.SessionExternalID, item.Turn.UUID)
	defer w.status.RecordMCPFinish(item.ToolUUID)

	if hasWatcher {
		rootTurn := item.Turn.UUID
		if resolved, err := w.database.HarnessTurnRootUUID(ctx, item.Turn); err == nil && resolved != "" {
			rootTurn = resolved
		}
		if watcher.Bind(harnessworker.ControlTarget{
			SessionUUID: item.Turn.SessionUUID, ThreadUUID: item.Turn.EffectiveThreadUUID(),
			TurnUUID: item.Turn.UUID, RootTurnUUID: rootTurn,
		}, callCancel) {
			w.completeCall(ctx, item, target.ServerName, mcpclient.CallOutcome{State: db.HarnessMCPCallStateCancelled, ErrorMessage: "Tool call interrupted."}, canSpill, time.Since(startedAt))
			return
		}
	}
	onDelta := func(data []byte) {
		_ = w.queue.PublishToolDelta(item.Turn.SessionUUID, item.Turn.EffectiveThreadUUID(), item.ToolUUID, data)
	}
	outcome := w.callThroughProxy(callCtx, item, target, onDelta)
	w.completeCall(ctx, item, target.ServerName, outcome, canSpill, time.Since(startedAt))
}

func (w *Worker) formatCallResult(ctx context.Context, item db.HarnessToolExecution, outcome mcpclient.CallOutcome, canSpill bool, elapsed time.Duration) sessioncontract.HarnessToolResult {
	var spillStore toolpolicy.SpillStore
	callCtx := ctx
	var cancel context.CancelFunc
	if canSpill && w.attachments != nil && item.SessionExternalID != "" {
		callCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), w.spillTimeout)
		defer cancel()
		spillStore = codesessions.NewFilestoreToolSpillStore(w.attachments, item.Turn.WorkspaceUUID, item.SessionExternalID, w.logger)
	}
	result := codesessions.FormatHarnessMCPResultWithTiming(callCtx, outcome.State, outcome.Result, outcome.ErrorMessage, item.ToolName, item.ToolUUID, spillStore, item.SessionExternalID, elapsed, defaultCallTimeout)
	if spillStore != nil && !result.Failed && len(result.Media) == 0 && !toolpolicy.HasSpillNotice(result.Text) {
		budget := codesessions.ToolBatchShare(callCtx, w.database, item.Turn, item.ToolUUID, len(result.Text))
		if budget > 0 && len(result.Text) > budget {
			if preview, ok := codesessions.SpillHarnessToolPreview(callCtx, item.ToolName, item.ToolUUID, result.Text, spillStore, item.SessionExternalID, budget); ok {
				result.Text = preview
			}
		}
	}
	return result
}

func (w *Worker) completeCall(ctx context.Context, item db.HarnessToolExecution, serverName string, outcome mcpclient.CallOutcome, canSpill bool, elapsed time.Duration) {
	formatted := w.formatCallResult(ctx, item, outcome, canSpill, elapsed)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbWriteTimeout)
	defer cancel()
	updated, err := w.database.CompleteHarnessMCPToolCall(writeCtx, db.HarnessMCPToolCallCompletion{
		SessionUUID: item.Turn.SessionUUID, ThreadUUID: item.Turn.EffectiveThreadUUID(),
		ExecutionTurnUUID: item.Turn.UUID, ToolUUID: item.ToolUUID, ServerName: serverName,
		State: outcome.State, ResultText: formatted.Text, ResultMedia: formatted.Media, ResultFailed: formatted.Failed,
	})
	if err != nil {
		w.logger.WarnContext(writeCtx, "complete harness mcp tool call failed", "tool_uuid", item.ToolUUID, "error", err)
		return
	}
	if updated {
		w.publishToolEvent(writeCtx, mcpCallFromExecution(item, serverName, outcome.State))
	}
}

func mcpCallFromExecution(item db.HarnessToolExecution, serverName, state string) db.HarnessMCPToolCall {
	return db.HarnessMCPToolCall{
		ToolUUID: item.ToolUUID, OrganizationUUID: item.Turn.OrganizationUUID, WorkspaceUUID: item.Turn.WorkspaceUUID,
		SessionUUID: item.Turn.SessionUUID, ThreadUUID: item.Turn.EffectiveThreadUUID(),
		CodeSessionUUID: item.CodeSessionUUID, ExecutionTurnUUID: item.Turn.UUID,
		ToolName: item.ToolName, ServerName: serverName, State: state,
	}
}

func (w *Worker) publishToolEvent(ctx context.Context, call db.HarnessMCPToolCall) {
	if err := w.queue.PublishToolEvent(ctx, db.ResolveHarnessMCPToolEvent(call)); err != nil {
		w.logger.WarnContext(ctx, "publish harness mcp tool event failed", "session_uuid", call.SessionUUID, "tool_uuid", call.ToolUUID, "error", err)
	}
}

type proxyRoundTripper struct {
	base             http.RoundTripper
	proxyURL         *url.URL
	usesQueryTarget  bool
	workerToken      string
	toolUUID         string
	threadExternalID string
}

func (t *proxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	rewritten := *t.proxyURL
	if t.usesQueryTarget {
		q := rewritten.Query()
		q.Set("mcp_url", req.URL.String())
		rewritten.RawQuery = q.Encode()
	} else if req.URL.RawQuery != "" {
		rewritten.RawQuery = req.URL.RawQuery
	}
	out.URL, out.Host = &rewritten, rewritten.Host
	out.Header.Set("Authorization", "Bearer "+t.workerToken)
	out.Header.Set(sessioncontract.HeaderHarnessMCPCallID, t.toolUUID)
	if t.threadExternalID != "" {
		out.Header.Set(headerRuntimeThread, t.threadExternalID)
	}
	return t.base.RoundTrip(out)
}

func (w *Worker) callThroughProxy(ctx context.Context, item db.HarnessToolExecution, target codesessions.HarnessMCPExecutionTarget, onDelta func([]byte)) mcpclient.CallOutcome {
	proxyStr := w.apiURL + "/v2/ccr-sessions/" + url.PathEscape(item.CodeSessionExternalID) + "/mcp?mcp_url=" + url.QueryEscape(target.ServerURL)
	if parsed, err := url.Parse(target.ServerURL); err == nil {
		if _, recognized, tErr := tunnels.RecognizeTarget(parsed, w.tunnelConfig); recognized && tErr == nil {
			proxyStr = w.apiURL + "/v2/ccr-sessions/" + url.PathEscape(item.CodeSessionExternalID) + "/mcp/" + url.PathEscape(target.ServerName)
		}
	}
	parsedProxy, err := url.Parse(proxyStr)
	if err != nil {
		return mcpclient.CallOutcome{State: db.HarnessMCPCallStateConnectionFailed, ErrorMessage: "invalid proxy url: " + err.Error()}
	}
	base := w.httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	var traceParent, traceState string
	if item.TraceAnchor.TraceID != "" {
		toolSpanID := tracecontext.SpanIDFromUUID(item.ToolUUID)
		traceParent = tracecontext.Format(item.TraceAnchor.TraceID, toolSpanID, item.TraceAnchor.Sampled)
		traceState = item.TraceAnchor.TraceState
	}
	return mcpclient.CallTool(ctx, &proxyRoundTripper{
		base: base, proxyURL: parsedProxy, usesQueryTarget: parsedProxy.Query().Has("mcp_url"),
		workerToken: w.workerToken, toolUUID: item.ToolUUID, threadExternalID: item.ThreadExternalID,
	}, mcpclient.CallRequest{
		ServerURL: target.ServerURL, Headers: target.Headers,
		RemoteToolName: target.RemoteToolName, Arguments: target.Arguments,
		TraceParent: traceParent, TraceState: traceState,
	}, onDelta)
}
