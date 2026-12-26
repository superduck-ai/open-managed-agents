package harnessworker

import (
	"cmp"
	"context"
	"errors"
	"hash/crc32"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/agentspans"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/harnesslease"
	"github.com/superduck-ai/open-managed-agents/internal/harnesssupervisor"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

const (
	DefaultMaxConcurrentDeliveries  = 64
	TurnLeaseDuration               = 30 * time.Second
	leaseDuration                   = TurnLeaseDuration
	heartbeatPeriod                 = 5 * time.Second
	settleTimeout                   = 5 * time.Second
	retryDelay                      = 2 * time.Second
	DefaultLLMRetryInlineMaxDelay   = 5 * time.Second
	defaultThreadPrefixCacheEntries = 1024
)

var errNeedsRedelivery = errors.New("harness turn needs redelivery")

type Worker struct {
	registry               *harnesssupervisor.Registry
	drainTimeout           time.Duration
	deliverySlots          chan struct{}
	resumesSlots           chan struct{}
	continuationsSlots     chan struct{}
	resumeArbiter          *resumeQuotaArbiter
	database               *db.DB
	objects                storage.ObjectStore
	eventPayloads          *eventpayload.Store
	documentService        *codesessions.Service
	queue                  *Queue
	affinity               AffinityStore
	affinityWrites         *affinityWriteCache
	affinityState          *affinityLifecycle
	leaseTracker           *harnesslease.Tracker
	recoveryLeader         tokenRecoveryLeader
	directModels           *messages.DirectExecutor
	modelCapabilities      *modelcaps.Store
	turnStarter            modelTurnStarter
	directRuntime          harnessDirectRuntime
	logger                 *slog.Logger
	status                 *StatusTracker
	historyCache           *ConversationCache
	fileImageCache         *attremote.ByteCache[cachedImageValue]
	imageStore             *attremote.Store
	workerID               string
	incarnation            string
	extraExtensions        []cloudharness.Extension
	customPipeline         *cloudharness.StepPipeline
	coreTools              *cloudharness.ToolRegistry
	skillCatalog           *skillCatalogCache
	compactionConfig       *compactionbasic.Config
	inheritSummaryEffort   []string
	pressureFailures       *pressureFailureCache
	llmCaller              llm.Caller
	llmRetryPolicy         *llm.RetryPolicy
	llmRetryInlineMaxDelay *time.Duration
	firstTokenTimeout      time.Duration
	requestTimeout         time.Duration
	streamIdleTimeout      time.Duration
	turnContinuation       TurnContinuationHandler
	clock                  func() time.Time
	agentSpans             *agentspans.Sink
	spanPrimary            func(context.Context, string, string, string) string
	statusEventPublisher   func(context.Context, string, string, []db.SessionEvent)
	threadPrefixes         *threadPrefixCache
	providerCatalog        *providerCatalogCache
}

func New(database *db.DB, queue *Queue, logger *slog.Logger) *Worker {
	resumesSlots, continuationsSlots, resumeArbiter := newResumesQuota(DefaultMaxConcurrentDeliveries)
	worker := &Worker{
		pressureFailures:   newPressureFailureCache(),
		deliverySlots:      make(chan struct{}, DefaultMaxConcurrentDeliveries),
		resumesSlots:       resumesSlots,
		continuationsSlots: continuationsSlots,
		resumeArbiter:      resumeArbiter,
		database:           database,
		eventPayloads:      eventpayload.New(database, nil),
		queue:              queue,
		affinityWrites:     newAffinityWriteCache(defaultAffinityWriteThrottle),
		affinityState:      newAffinityLifecycle(),
		logger:             logger,
		historyCache:       NewConversationCache(HistoryCacheOptions{Logger: logger}),
		fileImageCache:     attremote.NewByteCache[cachedImageValue](attachment.DefaultCacheMaxBytes),
		threadPrefixes:     newThreadPrefixCache(defaultThreadPrefixCacheEntries),
		skillCatalog:       newSkillCatalogCache(defaultSkillCatalogCacheMaxEntries),
		providerCatalog:    newProviderCatalogCache(defaultProviderCatalogCacheTTL),
	}
	if pipeline, err := worker.validateExtensionsWith(nil); err == nil && pipeline != nil {
		worker.coreTools = pipeline.Tools()
	}
	return worker
}

func (w *Worker) WithObjectStore(objects storage.ObjectStore) *Worker {
	w.objects = objects
	w.eventPayloads = eventpayload.New(w.database, objects)
	if w.database != nil && objects != nil {
		w.imageStore = brainattachments.NewRemoteStore(w.database, objects, sessioncontract.HarnessToolMediaMaxBytes)
	} else {
		w.imageStore = nil
	}
	return w
}

func (w *Worker) WithHistoryCache(cache *ConversationCache) *Worker {
	if cache != nil {
		w.historyCache = cache
		if w.status != nil {
			w.historyCache.SetObserver(w.status.SetHistoryCacheStats)
		}
	}
	return w
}

func (w *Worker) WithRegistry(r *harnesssupervisor.Registry) *Worker {
	w.registry = r
	return w
}

func (w *Worker) WithWorkerID(workerID string) *Worker {
	w.workerID = workerID
	return w
}

func (w *Worker) WithIncarnation(incarnation string) *Worker {
	w.incarnation = incarnation
	return w
}

func (w *Worker) WithAffinityStore(store AffinityStore) *Worker {
	w.affinity = store
	return w
}

func (w *Worker) WithLeaseTracker(tracker *harnesslease.Tracker) *Worker {
	w.leaseTracker = tracker
	return w
}

type tokenRecoveryLeader interface {
	TryLead(ctx context.Context, role string) (bool, error)
	Release(ctx context.Context, role string)
}

func (w *Worker) WithRecoveryLeader(leader tokenRecoveryLeader) *Worker {
	w.recoveryLeader = leader
	return w
}

func (w *Worker) recordSessionAffinity(sessionUUID, threadUUID string, isDirect bool) {
	if w == nil || w.affinity == nil || w.workerID == "" || w.incarnation == "" || sessionUUID == "" {
		return
	}
	if w.affinityState != nil && w.affinityState.isDraining() {
		return
	}
	if threadUUID != "" && threadUUID != sessionUUID {
		return
	}
	now := w.now()
	if isDirect && w.affinityWrites.shouldSkipDirectRefresh(sessionUUID, now) {
		return
	}
	store := w.affinity
	writes := w.affinityWrites
	entry := AffinityEntry{
		WorkerID:    w.workerID,
		Incarnation: w.incarnation,
		UpdatedAt:   now.UTC(),
	}
	w.affinityState.launch(func(writeCtx context.Context) {
		if err := store.Set(writeCtx, sessionUUID, entry); err == nil {
			writes.markWritten(sessionUUID, now)
		}
	})
}

func (w *Worker) WithAgentSpans(sink *agentspans.Sink) *Worker {
	w.agentSpans = sink
	return w
}

func (w *Worker) WithLLMCaller(caller llm.Caller) *Worker {
	w.llmCaller = caller
	return w
}

func (w *Worker) effectiveLLMCaller() llm.Caller {
	if w != nil && w.llmCaller != nil {
		return w.llmCaller
	}
	return llmfantasy.NewClient(llmfantasy.ClientOptions{
		StreamIdleTimeout: w.effectiveStreamIdleTimeout(),
	})
}

func (w *Worker) WithModelTimeouts(first, idle, total time.Duration) *Worker {
	w.firstTokenTimeout, w.streamIdleTimeout, w.requestTimeout = first, idle, total
	return w
}

func (w *Worker) effectiveStreamIdleTimeout() time.Duration {
	if w != nil && w.streamIdleTimeout > 0 {
		return w.streamIdleTimeout
	}
	return llm.DefaultStreamIdleTimeout
}

func (w *Worker) effectiveLLMRetryInlineMaxDelay() time.Duration {
	if w != nil && w.llmRetryInlineMaxDelay != nil {
		return *w.llmRetryInlineMaxDelay
	}
	return DefaultLLMRetryInlineMaxDelay
}

func (w *Worker) WithClock(clock func() time.Time) *Worker {
	w.clock = clock
	return w
}

func (w *Worker) now() time.Time {
	if w != nil && w.clock != nil {
		return w.clock()
	}
	return time.Now()
}

func (w *Worker) HistoryCache() *ConversationCache {
	return w.historyCache
}

func (w *Worker) SetStatusTracker(tracker *StatusTracker) {
	w.status = tracker
	if w.historyCache != nil && tracker != nil {
		w.historyCache.SetObserver(tracker.SetHistoryCacheStats)
	}
}

func (w *Worker) RunOnce(ctx context.Context, wait, timeout time.Duration) (bool, error) {
	if w.leaseTracker != nil {

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.leaseTracker.Run(runCtx)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	message, err := w.queue.fetchOne(ctx, wait)
	if err != nil || message == nil {
		return false, err
	}
	return true, w.executeDelivery(ctx, message, timeout, nil)
}

func (w *Worker) executeDelivery(ctx context.Context, message jetstream.Msg, timeout time.Duration, loop *deliveryLoop) error {
	execute, cancel := newDeliveryBudget(ctx, timeout)
	defer cancel()
	delivery, err := decodeDelivery(message.Data())
	if err != nil {
		return errors.Join(err, message.Term())
	}
	message = observeDelivery(execute, message, delivery.resumeKind() != "", w.now)
	return w.runDelivery(execute, delivery, message, loop)
}

func (w *Worker) executeDirectDelivery(ctx context.Context, payload []byte, timeout time.Duration, loop *deliveryLoop) error {
	execute, cancel := newDeliveryBudget(ctx, timeout)
	defer cancel()
	delivery, err := decodeDelivery(payload)
	if err != nil {
		return err
	}
	return w.runDelivery(execute, delivery, nil, loop)
}

type deliveryBudget struct {
	context.Context
	owner context.Context
}

func newDeliveryBudget(parent context.Context, timeout time.Duration) (deliveryBudget, context.CancelFunc) {
	scheduler, cancel := context.WithTimeout(parent, timeout)
	return deliveryBudget{Context: scheduler, owner: parent}, cancel
}

func (b deliveryBudget) execution(kind string) context.Context {
	if kind == db.HarnessToolTask {
		return b.Context
	}
	return b.owner
}

func (w *Worker) runDelivery(ctx deliveryBudget, delivery deliveryEnvelope, message jetstream.Msg, loop *deliveryLoop) error {
	ref, work := delivery.Turn, delivery.claim(message != nil)
	if kind := delivery.resumeKind(); kind != "" {
		task, found, err := w.database.HarnessResumeWork(ctx, ref, kind)
		if err != nil {
			return redeliver(message, err)
		}
		if !found {
			return ackMessage(ctx, message)
		}
		ref = task.Ref
		work = nextWork(work, task)
	}
	for ctx.Err() == nil {
		next, err := w.runWork(ctx, message, ref, work, delivery, loop)
		if err != nil || next == nil {
			return err
		}
		if ctx.Err() != nil && next.WakePending && next.InputUUID != "" && next.InputUUID != delivery.Turn.UUID {
			settle, cancel := context.WithTimeout(ctx.owner, settleTimeout)
			defer cancel()
			w.logger.InfoContext(settle, "harness delivery budget yielded", "turn_id", ref.UUID, "task_id", next.UUID)
			return ackMessage(settle, message)
		}
		work = nextWork(work, *next)
	}
	return w.redeliverDelivery(ctx, message, ref, retryDelay, ctx.Err())
}

func nextWork(delivery db.HarnessTurnDelivery, task db.HarnessTask) db.HarnessTurnDelivery {
	delivery.FromTurnsQueue = false
	delivery.TaskUUID, delivery.ToolUUID, delivery.Kind = task.UUID, task.ToolUUID, task.Kind
	if task.InputUUID != "" {
		delivery.InputUUID = task.InputUUID
	}
	return delivery
}

func (w *Worker) runWork(budget deliveryBudget, message jetstream.Msg, ref db.HarnessTurnRef, work db.HarnessTurnDelivery, input deliveryEnvelope, loop *deliveryLoop) (*db.HarnessTask, error) {
	ctx := budget.Context
	token, err := codesessions.NewModelAccessToken()
	if err != nil {
		return nil, redeliver(message, err)
	}
	watcher, watchErr := w.queue.watchControl(ctx, ref.SessionUUID, w.logger)
	if watchErr != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "harness control subscription failed", "session_uuid", ref.SessionUUID, "turn_id", ref.UUID, "error", watchErr)
	}
	defer watcher.close()
	tokenHash := auth.HashAPIKey(token)
	var leaseHandle *harnesslease.Handle
	if w.leaseTracker != nil {
		leaseHandle, err = w.leaseTracker.Acquire(ctx, harnesslease.Spec{
			WorkspaceUUID: ref.WorkspaceUUID,
			SessionUUID:   ref.SessionUUID,
			ThreadUUID:    ref.EffectiveThreadUUID(),
			TurnUUID:      ref.UUID,
			TokenHash:     tokenHash,
		})
		if err != nil {
			return nil, w.redeliverDelivery(ctx, message, ref, retryDelay, err)
		}
		defer leaseHandle.Release()
	}
	work.WorkerID = w.workerID
	work.RedisLease = leaseHandle != nil
	claim, err := w.database.ClaimHarnessTurn(ctx, ref, work, tokenHash, time.Now().Add(leaseDuration))
	claim.Lease.DirectDelivery = message == nil
	if w.registry != nil && message == nil && err == nil && input.resumeKind() == "" && !claim.Superseded && !terminal(claim.State) {
		defer w.registry.Track(claim.CodeSession.SessionExternalID, claim.Lease, tokenHash)()
	}
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidState) {
		return nil, ackMessage(ctx, message)
	}
	if err != nil {
		retry, releaseErr := w.shutdownClaim(ctx, loop != nil, input, work, claim, tokenHash, err)
		if releaseErr != nil {
			return nil, w.redeliverDelivery(ctx, message, ref, retryDelay, err, releaseErr)
		}
		if retry {
			return nil, w.handoffDelivery(ctx, message, ref, err)
		}
		return nil, w.redeliverDelivery(ctx, message, ref, retryDelay, err)
	}
	if len(claim.StatusEvents) > 0 && w.statusEventPublisher != nil {
		w.statusEventPublisher(ctx, claim.Session.WorkspaceUUID, claim.Session.ExternalID, claim.StatusEvents)
	}
	if claim.Superseded {
		return &claim.Task, nil
	}
	if claim.RecoveryScheduled {
		return nil, ackMessage(ctx, message)
	}
	if terminal(claim.State) {
		if err := ackMessage(ctx, message); err != nil {
			return nil, err
		}
		w.logger.InfoContext(ctx, "harness settled delivery acknowledged", "turn_id", ref.UUID, "state", claim.State)
		return nil, nil
	}
	w.recordSessionAffinity(claim.Lease.Ref.SessionUUID, claim.Lease.Ref.EffectiveThreadUUID(), message == nil)
	loop.logClaim(ctx, w.logger,
		slog.String("task_id", cmp.Or(claim.Task.UUID, claim.Lease.Ref.UUID)),
		slog.String("task_kind", cmp.Or(claim.Task.Kind, db.HarnessModelTask)),
		slog.String("turn_id", claim.Lease.Ref.UUID), slog.String("session_id", claim.CodeSession.SessionExternalID))
	ctx = budget.execution(claim.Task.Kind)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	target := controlTarget{
		sessionUUID:  claim.Lease.Ref.SessionUUID,
		threadUUID:   claim.Lease.Ref.EffectiveThreadUUID(),
		turnUUID:     claim.Lease.Ref.UUID,
		rootTurnUUID: claim.RootTurnUUID(),
		workerEpoch:  claim.Lease.Epoch,
	}
	var (
		settledState string
		runErr       error
		heartbeatErr error
	)
	if !watcher.bind(target, cancel) {
		done := make(chan error, 1)
		if leaseHandle != nil {
			go w.watchRedisLease(runCtx, cancel, claim.Lease.Ref.UUID, leaseHandle.Context(), message, done)
		} else {
			go w.heartbeat(runCtx, cancel, claim.Lease, message, done)
		}
		settledState, runErr = w.executeWork(withControlWatcher(runCtx, watcher), claim, token, input)
		cancel()
		heartbeatErr = <-done
	}
	return w.settle(ctx, claim, message, workResult{serving: loop != nil, controlled: watcher.cancelled(), settledState: settledState, runErr: runErr, heartbeatErr: heartbeatErr})
}

func firstHeartbeatDelay(turnID string) time.Duration {
	if turnID == "" {
		return heartbeatPeriod
	}
	const earliest = 2 * time.Second
	const phases = uint32((heartbeatPeriod-earliest)/time.Millisecond + 1)
	return earliest + time.Duration(crc32.ChecksumIEEE([]byte(turnID))%phases)*time.Millisecond
}

func (w *Worker) heartbeat(ctx context.Context, cancel context.CancelFunc, lease db.HarnessTurnLease, message jetstream.Msg, done chan<- error) {
	ticker := time.NewTicker(firstHeartbeatDelay(lease.Ref.UUID))
	defer ticker.Stop()
	first := true
	for {
		select {
		case <-ctx.Done():
			done <- nil
			return
		case <-ticker.C:
			if first {
				ticker.Reset(heartbeatPeriod)
				first = false
			}
			err := w.database.RenewHarnessTurn(ctx, lease, time.Now().Add(leaseDuration))
			if err == nil && message != nil {
				err = message.InProgress()
			}
			if err != nil {
				cancel()
				done <- err
				return
			}
		}
	}
}

func (w *Worker) watchRedisLease(ctx context.Context, cancel context.CancelFunc, turnID string, leaseCtx context.Context, message jetstream.Msg, done chan<- error) {
	if message == nil {
		select {
		case <-ctx.Done():
			done <- nil
		case <-leaseCtx.Done():
			cancel()
			done <- db.ErrWorkerEpochMismatch
		}
		return
	}
	ticker := time.NewTicker(firstHeartbeatDelay(turnID))
	defer ticker.Stop()
	first := true
	for {
		select {
		case <-ctx.Done():
			done <- nil
			return
		case <-leaseCtx.Done():
			cancel()
			done <- db.ErrWorkerEpochMismatch
			return
		case <-ticker.C:
			if first {
				ticker.Reset(heartbeatPeriod)
				first = false
			}
			if err := message.InProgress(); err != nil {
				cancel()
				done <- err
				return
			}
		}
	}
}

func (r workResult) canReleaseTurn(err error) bool {
	return !r.controlled && !errors.Is(err, db.ErrWorkerEpochMismatch)
}

func (w *Worker) acknowledgeTerminal(ctx context.Context, claim db.HarnessTurnClaim, message jetstream.Msg, state string) error {
	if state == "failed" {
		w.emitSettledTurnSpan(ctx, claim, "error", agentspans.StatusError, "api_error")
	} else if state == "completed" && claim.Task.Kind == db.HarnessCompactionTask {
		w.emitCompletedCompactionTurnSpan(ctx, claim)
	}
	return w.acknowledge(ctx, message, claim.Lease.Ref, state)
}

func (w *Worker) settle(ctx context.Context, claim db.HarnessTurnClaim, message jetstream.Msg, result workResult) (*db.HarnessTask, error) {
	shutdown := result.shutdownModel(ctx, claim)
	runErr := errors.Join(result.runErr, result.heartbeatErr)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	lease := claim.Lease
	if !shutdown && runErr == nil && terminal(result.settledState) {
		return nil, w.acknowledgeTerminal(ctx, claim, message, result.settledState)
	}
	release := w.database.ReleaseHarnessTurn
	if shutdown {
		release = w.database.HandoffHarnessTurn
	}
	releaseStep := func(ctx context.Context) error {
		return release(ctx, lease)
	}
	prepare := func(ctx context.Context) (db.HarnessTask, string, error) {
		task, state, err := w.database.HarnessTurnTask(ctx, lease.Ref)
		if shutdown && err == nil && state == "running" && task.SameIdentity(claim.Task) {
			err = releaseStep(ctx)
		}
		return task, state, err
	}
	task, state, err := prepare(ctx)
	if shutdown && retryShutdownRelease(ctx, err) {
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
		defer cancel()
		task, state, err = prepare(ctx)
	}
	if err != nil {
		return nil, w.redeliverDelivery(ctx, message, lease.Ref, retryDelay, runErr, err)
	}
	if terminal(state) {
		return nil, w.acknowledgeTerminal(ctx, claim, message, state)
	}
	if task.UUID != claim.Task.UUID {
		return &task, nil
	}
	if hasNewRecoveryWake(claim.Task, task, state) {
		return nil, w.acknowledgeRecovery(ctx, message, claim, runErr)
	}
	if state == "running" && !shutdown {
		if errors.Is(runErr, db.ErrSessionBudgetReached) {
			parked, parkErr := w.database.ParkHarnessBudget(ctx, lease)
			if parkErr == nil {
				if parked {
					return nil, w.acknowledge(ctx, message, lease.Ref, db.HarnessWaitingBudget)
				}
				return nil, w.redeliverDelivery(ctx, message, lease.Ref, retryDelay, nil)
			}
			runErr = errors.Join(runErr, parkErr)
		}
		if errors.Is(runErr, cloudharness.ErrStepRejected) {
			if handled, settleErr := w.settleRejectedRunning(ctx, claim, message, runErr); handled {
				return nil, settleErr
			} else if settleErr != nil {
				runErr = errors.Join(runErr, settleErr)
			}
		}
		if result.canReleaseTurn(runErr) {
			if shouldFailStep(claim, runErr) {
				return nil, w.failRunningStep(ctx, claim, message, runErr)
			}
			err = releaseStep(ctx)
			if err == nil {
				return nil, w.acknowledgeRecovery(ctx, message, claim, runErr)
			}
		}
	}
	handoff := shutdown && task.SameIdentity(claim.Task) && (state == "pending" || state == "running")
	return w.retryUnsettled(ctx, claim, message, handoff, errors.Join(runErr, err))
}

func hasNewRecoveryWake(previous, current db.HarnessTask, state string) bool {
	return state == "pending" && current.WakePending && current.InputUUID != "" && current.InputUUID != previous.InputUUID
}

func (w *Worker) retryUnsettled(ctx context.Context, claim db.HarnessTurnClaim, message jetstream.Msg, handoff bool, runErr error) (*db.HarnessTask, error) {
	lease := claim.Lease
	var deferred *llmretry.DeferredRetryError
	if errors.As(runErr, &deferred) && deferred.Delay > 0 {
		return nil, w.redeliverDelivery(ctx, message, lease.Ref, deferred.Delay, runErr)
	}
	if handoff {
		released, checkErr := w.database.HarnessModelReleased(ctx, lease, claim.Task)
		if checkErr != nil {
			return nil, w.redeliverDelivery(ctx, message, lease.Ref, retryDelay, runErr, checkErr)
		}
		if released {
			return nil, w.handoffDelivery(ctx, message, lease.Ref, runErr)
		}
	}
	return nil, w.redeliverDelivery(ctx, message, lease.Ref, retryDelay, runErr)
}

func (w *Worker) settleRejectedRunning(ctx context.Context, claim db.HarnessTurnClaim, message jetstream.Msg, runErr error) (bool, error) {
	rejectErr := w.settleRejectedStep(ctx, claim, stepRejectReason(runErr))
	if rejectErr == nil {
		w.emitSettledTurnSpan(ctx, claim, "blocked", agentspans.StatusOK, "")
		return true, w.acknowledge(ctx, message, claim.Lease.Ref, "completed")
	}
	if errors.Is(rejectErr, db.ErrWorkerEpochMismatch) {
		return true, errors.Join(errNeedsRedelivery, rejectErr)
	}
	return false, rejectErr
}

func (w *Worker) settleRejectedStep(ctx context.Context, claim db.HarnessTurnClaim, reason string) error {
	if settler, ok := w.turnStarter.(stepRejectionSettler); ok {
		return settler.RejectHarnessStep(ctx, claim, reason)
	}
	if w.database == nil {
		return db.ErrInvalidState
	}
	_, err := w.database.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, db.HarnessModelRejected, nil, &db.HarnessModelCompletion{
		RejectReason: reason,
	})
	return err
}

func stepRejectReason(err error) string {
	var rejected *cloudharness.StepRejectedError
	if errors.As(err, &rejected) {
		return rejected.Reason
	}
	return ""
}

func (w *Worker) emitCompletedCompactionTurnSpan(ctx context.Context, claim db.HarnessTurnClaim) {
	stopReason := "end_turn"
	if claim.HitMaxTokens {
		stopReason = "max_tokens"
	}
	w.emitSettledTurnSpan(ctx, claim, stopReason, agentspans.StatusOK, "")
}

func terminal(state string) bool {
	return state == "completed" || state == "failed" || state == db.HarnessWaitingChoice ||
		state == db.HarnessWaitingTool || state == db.HarnessWaitingSubagent || state == db.HarnessWaitingBudget || state == db.HarnessInterrupted
}

func (w *Worker) executeWork(ctx context.Context, claim db.HarnessTurnClaim, token string, delivery deliveryEnvelope) (string, error) {
	if claim.Task.Kind == db.HarnessCompactionTask {
		return "", w.executeCompaction(ctx, claim)
	}
	if claim.Task.Kind == db.HarnessToolTask {
		tool, err := w.database.ActiveHarnessTool(ctx, claim.Lease.Ref, claim.Task.UUID, claim.Lease.Epoch)
		if err != nil {
			return "", err
		}
		return w.executeTool(ctx, claim, tool)
	}
	if isModelStep(claim.Task.Kind) && claim.Attempts > db.HarnessModelAttempts {
		return "", errStepAttemptsExhausted
	}
	return "", w.executeTextTurn(ctx, claim, token, delivery)
}

func (w *Worker) acknowledge(ctx context.Context, message jetstream.Msg, ref db.HarnessTurnRef, state string) error {
	if err := ackMessage(ctx, message); err != nil {
		return err
	}
	w.logger.InfoContext(ctx, "harness turn acknowledged", "turn_id", ref.UUID, "state", state)
	if state == "failed" {
		return errors.New("harness text turn failed")
	}
	return nil
}

func ackMessage(ctx context.Context, message jetstream.Msg) error {
	if message == nil {
		return nil
	}
	return message.DoubleAck(ctx)
}

func (w *Worker) redeliverDelivery(_ context.Context, message jetstream.Msg, _ db.HarnessTurnRef, delay time.Duration, errs ...error) error {
	return redeliverWithDelay(message, delay, errs...)
}

func (w *Worker) handoffDelivery(_ context.Context, message jetstream.Msg, _ db.HarnessTurnRef, runErr error) error {
	if message != nil {
		return handoffModel(message, runErr)
	}
	return errors.Join(errNeedsRedelivery, runErr)
}

func redeliver(message jetstream.Msg, errs ...error) error {
	return redeliverWithDelay(message, retryDelay, errs...)
}

func redeliverWithDelay(message jetstream.Msg, delay time.Duration, errs ...error) error {
	if message == nil {
		return errors.Join(errNeedsRedelivery, errors.Join(errs...))
	}
	return errors.Join(errNeedsRedelivery, errors.Join(errs...), message.NakWithDelay(delay))
}

func (w *Worker) acknowledgeRecovery(ctx context.Context, message jetstream.Msg, claim db.HarnessTurnClaim, cause error) error {
	if err := w.acknowledge(ctx, message, claim.Lease.Ref, "pending"); err != nil {
		return err
	}
	w.logger.InfoContext(ctx, "harness recovery scheduled", "turn_id", claim.Lease.Ref.UUID, "task_id", claim.Task.UUID, "worker_epoch", claim.Lease.Epoch, "direct_delivery", claim.Lease.DirectDelivery, "deadline_exceeded", errors.Is(cause, context.DeadlineExceeded))
	return nil
}
