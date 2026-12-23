package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	controlVersion              = 1
	controlSubjectPrefix        = sessioncontract.HarnessControlSubjectPrefix
	controlAllWildcardSubject   = controlSubjectPrefix + ">"
	controlAllToken             = "all"
	controlFlushTimeout         = 2 * time.Second
	controlCancelCaptureTimeout = 750 * time.Millisecond
	maxBufferedControls         = 64
	controlPendingMsgLimit      = 262144
	controlPendingBytesLimit    = 128 << 20
)

type controlEnvelope struct {
	Version      int       `json:"version"`
	Action       string    `json:"action"`
	Reason       string    `json:"reason,omitempty"`
	SessionUUID  string    `json:"session_uuid"`
	ThreadUUID   string    `json:"thread_uuid,omitempty"`
	TurnUUID     string    `json:"turn_uuid,omitempty"`
	RootTurnUUID string    `json:"root_turn_uuid,omitempty"`
	IssuedAt     time.Time `json:"issued_at"`
}

type controlTarget struct {
	sessionUUID  string
	threadUUID   string
	turnUUID     string
	rootTurnUUID string
	workerEpoch  int64
}

type controlWatcherKey struct{}

func withControlWatcher(ctx context.Context, watcher *controlWatcher) context.Context {
	if watcher == nil {
		return ctx
	}
	return context.WithValue(ctx, controlWatcherKey{}, watcher)
}

func controlWatcherFromContext(ctx context.Context) *controlWatcher {
	watcher, _ := ctx.Value(controlWatcherKey{}).(*controlWatcher)
	return watcher
}

type controlRouter struct {
	mu       sync.RWMutex
	watchers map[string][]*controlWatcher

	syncMu    sync.Mutex
	sub       *nats.Subscription
	syncedGen atomic.Uint64
}

type interruptedCapture struct {
	text   string
	blocks []db.HarnessInterruptedBlock
}

type controlWatcher struct {
	router      *controlRouter
	sessionUUID string
	logger      *slog.Logger
	mu          sync.Mutex
	bound       bool
	closed      bool
	target      controlTarget
	cancel      context.CancelFunc
	capture     func() interruptedCapture
	buffered    []controlEnvelope
	matched     *controlEnvelope
}

func (w *controlWatcher) setCapture(fn func() interruptedCapture) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.capture = fn
	w.mu.Unlock()
}

func controlSessionSubject(sessionUUID string) string {
	return controlSubjectPrefix + sessionUUID + "." + controlAllToken
}

func controlThreadSubject(sessionUUID, threadUUID string) string {
	return controlSubjectPrefix + sessionUUID + "." + threadUUID
}

func parseControlSubjectSession(subject string) (string, bool) {
	if !strings.HasPrefix(subject, controlSubjectPrefix) {
		return "", false
	}
	rest := subject[len(controlSubjectPrefix):]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot == len(rest)-1 {
		return "", false
	}
	return rest[:dot], true
}

func (e controlEnvelope) validate() error {
	if e.Version != controlVersion {
		return fmt.Errorf("unsupported harness control version %d", e.Version)
	}
	if e.Action != db.HarnessControlActionCancel && e.Action != db.HarnessControlActionReplay {
		return errors.New("unsupported harness control action")
	}
	if !canonicalUUID(e.SessionUUID) {
		return errors.New("invalid harness control session")
	}
	for _, optional := range []string{e.ThreadUUID, e.TurnUUID, e.RootTurnUUID} {
		if optional != "" && !canonicalUUID(optional) {
			return errors.New("invalid harness control scope")
		}
	}
	return nil
}

func (e controlEnvelope) subject() string {
	if e.ThreadUUID != "" {
		return controlThreadSubject(e.SessionUUID, e.ThreadUUID)
	}
	return controlSessionSubject(e.SessionUUID)
}

func decodeControl(data []byte) (controlEnvelope, error) {
	var envelope controlEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return controlEnvelope{}, errors.New("invalid harness control message")
	}
	return envelope, envelope.validate()
}

func matchesControl(envelope controlEnvelope, target controlTarget) bool {
	if envelope.Action != db.HarnessControlActionCancel || envelope.SessionUUID != target.sessionUUID {
		return false
	}
	if envelope.ThreadUUID != "" {
		return envelope.ThreadUUID == target.threadUUID && (envelope.TurnUUID == "" || envelope.TurnUUID == target.turnUUID)
	}
	return envelope.RootTurnUUID == "" || envelope.RootTurnUUID == target.rootTurnUUID
}

func (q *Queue) PublishControl(ctx context.Context, signal db.HarnessControlSignal) error {
	if q == nil || q.conn == nil {
		return nil
	}
	envelope, payload, err := encodeControlSignal(signal)
	if err != nil {
		return err
	}
	if err := q.conn.Publish(envelope.subject(), payload); err != nil {
		return err
	}
	flushCtx, cancel := context.WithTimeout(ctx, controlFlushTimeout)
	defer cancel()
	return q.conn.FlushWithContext(flushCtx)
}

func (q *Queue) RequestCancel(ctx context.Context, signal db.HarnessControlSignal) (*db.HarnessInterruptedPreview, error) {
	if q == nil || q.conn == nil {
		return nil, nil
	}
	envelope, payload, err := encodeControlSignal(signal)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, controlCancelCaptureTimeout)
	defer cancel()
	reply, err := q.conn.RequestWithContext(reqCtx, envelope.subject(), payload)
	if err != nil {
		return nil, nil
	}
	var preview db.HarnessInterruptedPreview
	if err := json.Unmarshal(reply.Data, &preview); err != nil {
		return nil, nil
	}
	if len(preview.Blocks) == 0 && strings.TrimSpace(preview.Text) == "" {
		return nil, nil
	}
	return &preview, nil
}

func encodeControlSignal(signal db.HarnessControlSignal) (controlEnvelope, []byte, error) {
	envelope := controlEnvelope{
		Version:      controlVersion,
		Action:       signal.Action,
		Reason:       signal.Reason,
		SessionUUID:  signal.SessionUUID,
		ThreadUUID:   signal.ThreadUUID,
		TurnUUID:     signal.TurnUUID,
		RootTurnUUID: signal.RootTurnUUID,
		IssuedAt:     time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := envelope.validate(); err != nil {
		return controlEnvelope{}, nil, err
	}
	payload, err := marshalJSONPayload(envelope)
	if err != nil {
		return controlEnvelope{}, nil, err
	}
	return envelope, payload, nil
}

func (q *Queue) watchControl(ctx context.Context, sessionUUID string, logger *slog.Logger) (*controlWatcher, error) {
	if q == nil || q.conn == nil || !canonicalUUID(sessionUUID) {
		return &controlWatcher{logger: logger}, nil
	}
	return q.controls.watch(ctx, q.conn, sessionUUID, logger)
}

func (r *controlRouter) isFastSynced(conn *nats.Conn) bool {
	if conn == nil || conn.Status() != nats.CONNECTED {
		return false
	}
	gen := r.syncedGen.Load()
	return gen > 0 && gen == conn.Stats().Reconnects+1
}

func (r *controlRouter) ensureSynced(ctx context.Context, conn *nats.Conn) error {
	if conn == nil {
		return nil
	}
	if r.isFastSynced(conn) {
		return nil
	}
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	if r.sub != nil && r.sub.IsValid() && r.isFastSynced(conn) {
		return nil
	}
	if r.sub == nil || !r.sub.IsValid() {
		r.syncedGen.Store(0)
		sub, err := conn.Subscribe(controlAllWildcardSubject, r.handleMessage)
		if err != nil {
			return err
		}
		_ = sub.SetPendingLimits(controlPendingMsgLimit, controlPendingBytesLimit)
		r.sub = sub
	}
	flushCtx, cancel := context.WithTimeout(ctx, controlFlushTimeout)
	defer cancel()
	for {
		before := conn.Stats().Reconnects
		if err := conn.FlushWithContext(flushCtx); err != nil {
			r.syncedGen.Store(0)
			return err
		}
		if conn.Status() == nats.CONNECTED && conn.Stats().Reconnects == before {
			r.syncedGen.Store(before + 1)
			return nil
		}
		if err := flushCtx.Err(); err != nil {
			r.syncedGen.Store(0)
			return err
		}
	}
}

func (r *controlRouter) watch(ctx context.Context, conn *nats.Conn, sessionUUID string, logger *slog.Logger) (*controlWatcher, error) {
	watcher := &controlWatcher{
		router:      r,
		sessionUUID: sessionUUID,
		logger:      logger,
	}
	r.mu.Lock()
	if r.watchers == nil {
		r.watchers = make(map[string][]*controlWatcher)
	}
	r.watchers[sessionUUID] = append(r.watchers[sessionUUID], watcher)
	r.mu.Unlock()

	if !r.isFastSynced(conn) {
		if err := r.ensureSynced(ctx, conn); err != nil {
			watcher.close()
			return &controlWatcher{logger: logger}, err
		}
	}
	return watcher, nil
}

func (r *controlRouter) unregister(sessionUUID string, target *controlWatcher) {
	if r == nil || target == nil {
		return
	}
	r.mu.Lock()
	list := r.watchers[sessionUUID]
	for i, candidate := range list {
		if candidate == target {
			last := len(list) - 1
			list[i] = list[last]
			list[last] = nil
			list = list[:last]
			if len(list) == 0 {
				delete(r.watchers, sessionUUID)
			} else {
				r.watchers[sessionUUID] = list
			}
			break
		}
	}
	r.mu.Unlock()
}

func (r *controlRouter) handleMessage(msg *nats.Msg) {
	if msg == nil {
		return
	}
	sessionUUID, ok := parseControlSubjectSession(msg.Subject)
	if !ok {
		return
	}
	r.mu.RLock()
	registered := r.watchers[sessionUUID]
	if len(registered) == 0 {
		r.mu.RUnlock()
		return
	}
	var inline [4]*controlWatcher
	targets := append(inline[:0], registered...)
	r.mu.RUnlock()

	envelope, err := decodeControl(msg.Data)
	if err != nil {
		return
	}
	var captured *db.HarnessInterruptedPreview
	for _, watcher := range targets {
		if preview := watcher.deliver(envelope); preview != nil && captured == nil {
			captured = preview
		}
	}
	if msg.Reply != "" && captured != nil {
		if raw, err := json.Marshal(captured); err == nil {
			_ = msg.Respond(raw)
		}
	}
}

func (w *controlWatcher) deliver(envelope controlEnvelope) *db.HarnessInterruptedPreview {
	w.mu.Lock()
	if w.closed || w.matched != nil {
		w.mu.Unlock()
		return nil
	}
	if !w.bound {
		if len(w.buffered) < maxBufferedControls {
			w.buffered = append(w.buffered, envelope)
		}
		w.mu.Unlock()
		return nil
	}
	if !matchesControl(envelope, w.target) {
		w.mu.Unlock()
		return nil
	}
	w.matched = &envelope
	cancel := w.cancel
	capture := w.capture
	target := w.target
	w.mu.Unlock()
	var captured interruptedCapture
	if capture != nil {
		captured = capture()
	}
	if cancel != nil {
		cancel()
	}
	w.logCancelled(envelope, target)
	return &db.HarnessInterruptedPreview{
		TurnUUID:    target.turnUUID,
		ThreadUUID:  target.threadUUID,
		WorkerEpoch: target.workerEpoch,
		Text:        captured.text,
		Blocks:      captured.blocks,
	}
}

func (w *controlWatcher) bind(target controlTarget, cancel context.CancelFunc) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	w.bound = true
	w.target = target
	w.cancel = cancel
	var matched *controlEnvelope
	for i := range w.buffered {
		if matchesControl(w.buffered[i], target) {
			env := w.buffered[i]
			matched = &env
			w.matched = matched
			break
		}
	}
	w.buffered = nil
	w.mu.Unlock()
	if matched != nil {
		if cancel != nil {
			cancel()
		}
		w.logCancelled(*matched, target)
		return true
	}
	return false
}

func (w *controlWatcher) logCancelled(envelope controlEnvelope, target controlTarget) {
	if w.logger == nil {
		return
	}
	w.logger.Info("harness turn cancelled by control signal",
		"session_uuid", target.sessionUUID,
		"thread_uuid", target.threadUUID,
		"turn_id", target.turnUUID,
		"root_turn_id", target.rootTurnUUID,
		"control_reason", envelope.Reason,
	)
}

func (w *controlWatcher) cancelled() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.matched != nil
}

func (w *controlWatcher) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	router := w.router
	sessionUUID := w.sessionUUID
	w.router = nil
	w.buffered = nil
	w.mu.Unlock()
	if router != nil {
		router.unregister(sessionUUID, w)
	}
}

type ControlTarget struct {
	SessionUUID  string
	ThreadUUID   string
	TurnUUID     string
	RootTurnUUID string
}

type ControlWatcher struct {
	watcher *controlWatcher
}

func (q *Queue) WatchControl(ctx context.Context, sessionUUID string, logger *slog.Logger) (*ControlWatcher, error) {
	watcher, err := q.watchControl(ctx, sessionUUID, logger)
	return &ControlWatcher{watcher: watcher}, err
}

func (w *ControlWatcher) Bind(target ControlTarget, cancel context.CancelFunc) bool {
	if w == nil || w.watcher == nil {
		return false
	}
	return w.watcher.bind(controlTarget{
		sessionUUID:  target.SessionUUID,
		threadUUID:   target.ThreadUUID,
		turnUUID:     target.TurnUUID,
		rootTurnUUID: target.RootTurnUUID,
	}, cancel)
}

func (w *ControlWatcher) Close() {
	if w == nil || w.watcher == nil {
		return
	}
	w.watcher.close()
}
