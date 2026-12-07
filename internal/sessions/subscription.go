package sessions

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type StreamEvent = sessionStreamEvent

type StreamOptions struct {
	ThreadID     string
	AfterEventID string
	WaitForInput bool
	DeltaTypes   map[string]struct{}
}

type EventSubscription struct {
	handler       *Handler
	sessionID     string
	threadID      string
	workspaceUUID string
	waitingInput  bool
	inputBoundary time.Time
	id            int64
	deliveries    <-chan streamDelivery
	connection    *streamConnection
	replay        []sessionStreamEvent
	replayHistory []sessionStreamEvent
	catchUp       func(context.Context, string, time.Time) ([]sessionStreamEvent, error)
	cursorID      string
	lastCursorID  string
	lastThreadSeq int64
	subscribedAt  time.Time
	pendingIDs    map[string]struct{}
	replayed      bool
	ctx           context.Context
	cancel        context.CancelFunc
	closeOnce     sync.Once
}

func (h *Handler) SubscribeEvents(ctx context.Context, sessionID string, options StreamOptions) (*EventSubscription, error) {
	session, err := h.authorizeSessionContext(ctx, sessionID, sessionAccessEventsRead)
	if err != nil {
		return nil, err
	}
	return h.subscribeSessionThread(ctx, session, options)
}

func (h *Handler) subscribeSessionThread(ctx context.Context, session db.Session, options StreamOptions) (*EventSubscription, error) {
	sessionID := session.ExternalID
	var err error
	var thread db.SessionThread
	if options.ThreadID == "" {
		thread, err = h.ensurePrimarySessionThread(ctx, session)
	} else {
		thread, err = h.db.GetSessionThread(ctx, session.WorkspaceUUID, sessionID, options.ThreadID)
		if err != nil {
			return nil, mapThreadLoadError(err, options.ThreadID)
		}
	}
	if err != nil {
		return nil, mapSessionLoadError(err, sessionID)
	}
	connection := newStreamConnection(thread.ExternalID, thread.ParentThreadUUID == nil, options.DeltaTypes)
	return h.subscribeSession(ctx, session, connection, options)
}

func (h *Handler) subscribeSession(ctx context.Context, session db.Session, connection *streamConnection, options StreamOptions) (*EventSubscription, error) {
	connection.cloudHarness = session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime
	cursorID := options.AfterEventID
	ctx, cancel := context.WithCancel(ctx)
	id, deliveries := h.streams.subscribeFiltered(session.WorkspaceUUID, session.ExternalID, streamSubscriberFilter{
		threadID:      connection.threadID,
		primaryThread: connection.primaryThread,
		deltaTypes:    connection.streamDeltaTypes,
	})
	if err := h.eventBus.Subscribe(ctx, session.ExternalID); err != nil {
		h.streams.unsubscribe(id)
		cancel()
		return nil, internalError("Could not subscribe to session event stream", err)
	}
	lastCursor := ""
	if !options.WaitForInput {
		lastCursor = cursorID
	}
	sub := &EventSubscription{
		handler:       h,
		sessionID:     session.ExternalID,
		threadID:      connection.threadID,
		id:            id,
		deliveries:    deliveries,
		connection:    connection,
		cursorID:      cursorID,
		lastCursorID:  lastCursor,
		subscribedAt:  time.Now().UTC(),
		pendingIDs:    make(map[string]struct{}),
		workspaceUUID: session.WorkspaceUUID,
		ctx:           ctx,
		cancel:        cancel,
	}
	if err := sub.initializeReplay(ctx, options.WaitForInput); err != nil {
		sub.Close()
		return nil, err
	}
	context.AfterFunc(ctx, sub.Close)
	return sub, nil
}

func (s *EventSubscription) Receive(ctx context.Context) (StreamEvent, error) {
	return s.receive(ctx, nil)
}

func (s *EventSubscription) ReceiveUntil(ctx context.Context, wake <-chan time.Time) (StreamEvent, error) {
	return s.receive(ctx, wake)
}

func (s *EventSubscription) receive(ctx context.Context, heartbeat <-chan time.Time) (StreamEvent, error) {
	for {
		if err := ctx.Err(); err != nil {
			return StreamEvent{}, err
		}
		if err := s.ctx.Err(); err != nil {
			return StreamEvent{}, err
		}
		select {
		case <-heartbeat:
			return StreamEvent{}, ErrStreamHeartbeat
		default:
		}
		if len(s.replay) > 0 {
			event := s.replay[0]
			s.replay = s.replay[1:]
			if s.connection.accepts(event) {
				if s.replayed {
					s.connection.observeLiveModelRequest(event)
				}
				s.observeDelivered(event)
				return event, nil
			}
			continue
		}
		if !s.replayed {
			s.connection.rememberReplay(s.cursorID, s.replayHistory)
			s.replayHistory = nil
			s.replayed = true
		}
		select {
		case <-heartbeat:
			return StreamEvent{}, ErrStreamHeartbeat
		case <-ctx.Done():
			return StreamEvent{}, ctx.Err()
		case <-s.ctx.Done():
			return StreamEvent{}, s.ctx.Err()
		case delivery, ok := <-s.deliveries:
			if !ok {
				return StreamEvent{}, io.EOF
			}
			if _, reset := delivery.(streamResetDelivery); reset {
				return StreamEvent{}, ErrStreamReset
			}
			value, ok := delivery.(sessionEventDelivery)
			if !ok {
				continue
			}
			event := value.event
			if s.waitingInput {
				if event.EventType == "session.deleted" {
					return StreamEvent{}, io.EOF
				}
				if event.ExternalID != s.cursorID || event.ProcessedAt.IsZero() || !s.connection.matches(event) {
					continue
				}
				if err := s.replayInput(ctx, event); err != nil {
					return StreamEvent{}, err
				}
				continue
			}
			orderTime := s.eventOrderTime(event)
			if !s.inputBoundary.IsZero() && !orderTime.IsZero() && orderTime.Before(s.inputBoundary) {
				continue
			}
			if s.orderLiveHistoryFromDB(ctx, event) {
				continue
			}
			accepted := s.connection.acceptsLive(event)
			if accepted {
				s.observeDelivered(event)
				return event, nil
			}
			if event.EventType == "session.deleted" {
				return StreamEvent{}, io.EOF
			}
		}
	}
}

func (s *EventSubscription) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.handler.streams.unsubscribe(s.id)
		if err := s.handler.eventBus.Unsubscribe(s.sessionID); err != nil {
			s.handler.logger.WarnContext(s.ctx, "unsubscribe session event stream", "session_id", s.sessionID, "error", err)
		}
	})
}

func (s *EventSubscription) initializeReplay(ctx context.Context, waitForInput bool) error {
	if waitForInput {
		anchor, err := s.handler.db.GetSessionEvent(ctx, s.workspaceUUID, s.sessionID, s.cursorID)
		if errors.Is(err, db.ErrNotFound) {
			return invalidRequest(db.ErrInvalidCursor)
		}
		if err != nil {
			return internalError("Could not load stream input", err)
		}
		event := sessionStreamEventFrom(anchor)
		if event.EventType != "user.message" || !s.connection.matches(event) {
			return invalidRequest(db.ErrInvalidCursor)
		}
		if event.ProcessedAt.IsZero() {
			s.waitingInput = true
			return nil
		}
		return s.replayInput(ctx, event)
	}
	replay, cursorSeq, err := s.handler.loadStreamReplay(ctx, s.workspaceUUID, s.sessionID, s.connection, s.cursorID)
	s.replay, s.replayHistory = replay, replay
	if cursorSeq > s.lastThreadSeq {
		s.lastThreadSeq = cursorSeq
	}
	return err
}

func (s *EventSubscription) replayInput(ctx context.Context, anchor sessionStreamEvent) error {
	replay, cursorSeq, err := s.handler.loadStreamReplay(ctx, s.workspaceUUID, s.sessionID, s.connection, s.cursorID)
	if err != nil {
		return err
	}
	s.waitingInput = false
	s.inputBoundary = s.eventOrderTime(anchor)
	s.replayed = false
	s.lastCursorID = anchor.ExternalID
	s.lastThreadSeq = max(anchor.ThreadSeq, cursorSeq)
	clear(s.pendingIDs)
	s.connection.replayedEventIDs = make(map[string]bool)
	s.replay = append([]sessionStreamEvent{anchor}, replay...)
	s.replayHistory = s.replay
	return nil
}

func (s *EventSubscription) observeDelivered(event sessionStreamEvent) {
	if event.ExternalID == "" || !maevents.IsPublicSessionHistoryEvent(event.EventType) {
		return
	}
	if s.connection.replayedEventIDs == nil {
		s.connection.replayedEventIDs = make(map[string]bool)
	}
	s.connection.replayedEventIDs[event.ExternalID] = !event.ProcessedAt.IsZero()
	if s.pendingIDs == nil {
		s.pendingIDs = make(map[string]struct{})
	}
	if event.ProcessedAt.IsZero() {
		s.pendingIDs[event.ExternalID] = struct{}{}
		return
	}
	delete(s.pendingIDs, event.ExternalID)
	if event.ThreadSeq > s.lastThreadSeq {
		s.lastThreadSeq = event.ThreadSeq
	}
	if len(s.pendingIDs) == 0 {
		s.lastCursorID = event.ExternalID
	}
}

func (s *EventSubscription) recoverFromGap(ctx context.Context, clearPreviews bool) error {
	if clearPreviews {
		clear(s.connection.activePreviewIDs)
		s.connection.liveModelRequestID, s.connection.previewSequence = "", 0
	}
	if s.catchUp == nil && (s.handler == nil || s.handler.db == nil) {
		return nil
	}
	if s.waitingInput {
		if s.handler == nil || s.handler.db == nil {
			return nil
		}
		anchor, err := s.handler.db.GetSessionEvent(ctx, s.workspaceUUID, s.sessionID, s.cursorID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil
			}
			return internalError("Could not reload stream input after gap", err)
		}
		ev := sessionStreamEventFrom(anchor)
		if !ev.ProcessedAt.IsZero() && s.connection.matches(ev) {
			return s.replayInput(ctx, ev)
		}
		return nil
	}
	if !s.replayed {
		s.connection.rememberReplay(s.cursorID, s.replayHistory)
		s.replayHistory = nil
		s.replayed = true
	}
	var (
		missed []sessionStreamEvent
		err    error
	)
	if s.catchUp != nil {
		missed, err = s.catchUp(ctx, s.lastCursorID, s.subscribedAt)
	} else {
		missed, err = s.handler.loadStreamCatchUp(ctx, s.workspaceUUID, s.sessionID, s.connection, s.lastCursorID, s.subscribedAt)
	}
	if err != nil {
		return err
	}
	if len(missed) > 0 {
		s.replay = append(s.replay, missed...)
	}
	return nil
}

func (s *EventSubscription) orderLiveHistoryFromDB(ctx context.Context, event sessionStreamEvent) bool {
	if !s.connection.cloudHarness || event.EventType == "session.deleted" || event.ProcessedAt.IsZero() {
		return false
	}
	if !maevents.IsPublicSessionHistoryEvent(event.EventType) || !s.connection.matches(event) {
		return false
	}
	if processed, seen := s.connection.replayedEventIDs[event.ExternalID]; seen && processed {
		return true
	}
	if event.ThreadSeq <= 0 || s.lastThreadSeq <= 0 {
		return false
	}
	if event.ThreadSeq <= s.lastThreadSeq {
		return true
	}
	if event.ThreadSeq == s.lastThreadSeq+1 {
		return false
	}
	if s.lastCursorID == "" || (s.catchUp == nil && (s.handler == nil || s.handler.db == nil || s.handler.eventPayloads == nil)) {
		return false
	}
	if err := s.recoverFromGap(ctx, false); err != nil {
		return false
	}
	return len(s.replay) > 0
}

func (s *EventSubscription) eventOrderTime(event sessionStreamEvent) time.Time {
	receivedAt := sessionInputReceivedAt(event.EventType, event.CreatedAt, s.connection.cloudHarness)
	if !receivedAt.IsZero() {
		return receivedAt
	}
	return event.ProcessedAt
}
