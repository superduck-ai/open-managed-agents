package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	controlVersion       = 1
	controlSubjectPrefix = "oma.harness.control.v1."
	controlAllToken      = "all"
	controlFlushTimeout  = 2 * time.Second
	maxBufferedControls  = 64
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
}

type controlWatcher struct {
	sub      *nats.Subscription
	logger   *slog.Logger
	mu       sync.Mutex
	bound    bool
	closed   bool
	target   controlTarget
	cancel   context.CancelFunc
	buffered []controlEnvelope
	matched  *controlEnvelope
}

func controlSessionSubject(sessionUUID string) string {
	return controlSubjectPrefix + sessionUUID + "." + controlAllToken
}

func controlThreadSubject(sessionUUID, threadUUID string) string {
	return controlSubjectPrefix + sessionUUID + "." + threadUUID
}

func controlWildcardSubject(sessionUUID string) string {
	return controlSubjectPrefix + sessionUUID + ".>"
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
		return err
	}
	payload, err := marshalJSONPayload(envelope)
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

func (q *Queue) watchControl(ctx context.Context, sessionUUID string, logger *slog.Logger) (*controlWatcher, error) {
	watcher := &controlWatcher{logger: logger}
	if q == nil || q.conn == nil || !canonicalUUID(sessionUUID) {
		return watcher, nil
	}
	sub, err := q.conn.Subscribe(controlWildcardSubject(sessionUUID), func(msg *nats.Msg) {
		watcher.handle(msg.Data)
	})
	if err != nil {
		return watcher, err
	}
	flushCtx, cancel := context.WithTimeout(ctx, controlFlushTimeout)
	defer cancel()
	if err := q.conn.FlushWithContext(flushCtx); err != nil {
		_ = sub.Unsubscribe()
		return watcher, err
	}
	watcher.sub = sub
	return watcher, nil
}

func (w *controlWatcher) handle(data []byte) {
	envelope, err := decodeControl(data)
	if err != nil {
		return
	}
	w.mu.Lock()
	if w.closed || w.matched != nil {
		w.mu.Unlock()
		return
	}
	if !w.bound {
		if len(w.buffered) < maxBufferedControls {
			w.buffered = append(w.buffered, envelope)
		}
		w.mu.Unlock()
		return
	}
	if !matchesControl(envelope, w.target) {
		w.mu.Unlock()
		return
	}
	w.matched = &envelope
	cancel := w.cancel
	target := w.target
	w.mu.Unlock()
	w.logCancelled(envelope, target)
	if cancel != nil {
		cancel()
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
		w.logCancelled(*matched, target)
		if cancel != nil {
			cancel()
		}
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

func (w *controlWatcher) close() {
	w.mu.Lock()
	w.closed = true
	sub := w.sub
	w.sub = nil
	w.buffered = nil
	w.mu.Unlock()
	if sub != nil {
		_ = sub.Unsubscribe()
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
