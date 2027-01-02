package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

const (
	streamHubShardCount   = 64
	streamHubShardMask    = streamHubShardCount - 1
	maxFinishedPreviewIDs = 64
)

type streamHubShard struct {
	mu          sync.Mutex
	byID        map[int64]*subscriber
	bySessionID map[string][]*subscriber
}

type streamHub struct {
	nextSubID atomic.Int64
	shards    [streamHubShardCount]streamHubShard
}

type subscriber struct {
	id            int64
	workspaceUUID string
	sessionID     string
	ch            chan streamDelivery
}

type streamDelivery interface {
	implStreamDelivery()
}

type sessionEventDelivery struct {
	event sessionStreamEvent
}

type streamResetDelivery struct{}

func (sessionEventDelivery) implStreamDelivery() {}
func (streamResetDelivery) implStreamDelivery()  {}

type streamConnection struct {
	threadID           string
	primaryThread      bool
	streamDeltaTypes   map[string]struct{}
	activePreviewIDs   map[string]struct{}
	finishedPreviewIDs map[string]struct{}
	finishedRing       []string
	finishedRingIdx    int
	replayedEventIDs   map[string]bool
}

func fnv1aShardIndex(key string, mask uint32) uint32 {
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return hash & mask
}

func newStreamHub() *streamHub {
	h := &streamHub{}
	for i := range h.shards {
		h.shards[i].byID = make(map[int64]*subscriber)
		h.shards[i].bySessionID = make(map[string][]*subscriber)
	}
	return h
}

func (h *streamHub) subscribe(workspaceUUID, sessionID string) (int64, <-chan streamDelivery) {
	shardIdx := fnv1aShardIndex(sessionID, streamHubShardMask)
	seq := h.nextSubID.Add(1)
	id := (seq << 6) | int64(shardIdx)
	ch := make(chan streamDelivery, 256)
	sub := &subscriber{
		id:            id,
		workspaceUUID: workspaceUUID,
		sessionID:     sessionID,
		ch:            ch,
	}
	shard := &h.shards[shardIdx]
	shard.mu.Lock()
	shard.byID[id] = sub
	shard.bySessionID[sessionID] = append(shard.bySessionID[sessionID], sub)
	shard.mu.Unlock()
	return id, ch
}

func (h *streamHub) unsubscribe(id int64) {
	shardIdx := uint32(id) & streamHubShardMask
	shard := &h.shards[shardIdx]
	shard.mu.Lock()
	if sub, ok := shard.byID[id]; ok {
		shard.removeLocked(id, sub)
		close(sub.ch)
	}
	shard.mu.Unlock()
}

func (s *streamHubShard) removeLocked(id int64, sub *subscriber) {
	delete(s.byID, id)
	subs := s.bySessionID[sub.sessionID]
	for i, existing := range subs {
		if existing.id == id {
			last := len(subs) - 1
			subs[i] = subs[last]
			subs[last] = nil
			subs = subs[:last]
			break
		}
	}
	if len(subs) == 0 {
		delete(s.bySessionID, sub.sessionID)
	} else {
		s.bySessionID[sub.sessionID] = subs
	}
}

func (h *streamHub) broadcastEvent(event sessionStreamEvent) {
	if !maevents.IsPublicSessionHistoryEvent(event.EventType) && !maevents.IsStreamDelta(event.EventType) {
		return
	}
	shard := &h.shards[fnv1aShardIndex(event.SessionExternalID, streamHubShardMask)]
	shard.mu.Lock()
	subs := shard.bySessionID[event.SessionExternalID]
	if len(subs) == 0 {
		shard.mu.Unlock()
		return
	}
	delivery := sessionEventDelivery{event: event}
	for i := len(subs) - 1; i >= 0; i-- {
		sub := subs[i]
		if sub.workspaceUUID != event.WorkspaceUUID {
			continue
		}
		shard.enqueueLocked(sub.id, sub, delivery)
	}
	shard.mu.Unlock()
}

func (h *streamHub) resetSession(sessionID string) {
	shard := &h.shards[fnv1aShardIndex(sessionID, streamHubShardMask)]
	shard.mu.Lock()
	subs := shard.bySessionID[sessionID]
	for i := len(subs) - 1; i >= 0; i-- {
		sub := subs[i]
		shard.enqueueLocked(sub.id, sub, streamResetDelivery{})
	}
	shard.mu.Unlock()
}

func (s *streamHubShard) enqueueLocked(id int64, sub *subscriber, delivery streamDelivery) {
	select {
	case sub.ch <- delivery:
	default:
		sessionMetrics.Get().sseSubscribersDropped.Add(context.Background(), 1)
		s.removeLocked(id, sub)
		close(sub.ch)
	}
}

func newStreamConnection(threadID string, primaryThread bool, streamDeltaTypes map[string]struct{}) *streamConnection {
	conn := &streamConnection{
		threadID:         threadID,
		primaryThread:    primaryThread,
		streamDeltaTypes: streamDeltaTypes,
	}
	if len(streamDeltaTypes) > 0 {
		conn.activePreviewIDs = make(map[string]struct{})
		conn.finishedPreviewIDs = make(map[string]struct{})
	}
	return conn
}

func (c *streamConnection) rememberFinishedPreview(id string) {
	if c.finishedPreviewIDs == nil {
		c.finishedPreviewIDs = make(map[string]struct{})
	}
	if _, exists := c.finishedPreviewIDs[id]; exists {
		return
	}
	if len(c.finishedRing) < maxFinishedPreviewIDs {
		c.finishedRing = append(c.finishedRing, id)
	} else {
		evicted := c.finishedRing[c.finishedRingIdx]
		delete(c.finishedPreviewIDs, evicted)
		c.finishedRing[c.finishedRingIdx] = id
		c.finishedRingIdx = (c.finishedRingIdx + 1) % maxFinishedPreviewIDs
	}
	c.finishedPreviewIDs[id] = struct{}{}
}

func (c *streamConnection) event(delivery streamDelivery) (sessionStreamEvent, bool) {
	switch delivery := delivery.(type) {
	case streamResetDelivery:
		clear(c.activePreviewIDs)
		return sessionStreamEvent{}, false
	case sessionEventDelivery:
		return delivery.event, c.accepts(delivery.event)
	}
	return sessionStreamEvent{}, false
}

func (c *streamConnection) accepts(event sessionStreamEvent) bool {
	if !c.matches(event) {
		return false
	}
	if maevents.IsPublicSessionHistoryEvent(event.EventType) {
		if processed, replayed := c.replayedEventIDs[event.ExternalID]; replayed {
			mutableInput := event.EventType == "user.message" || event.EventType == "user.tool_confirmation"
			if !mutableInput || processed || event.ProcessedAt.IsZero() {
				return false
			}
			c.replayedEventIDs[event.ExternalID] = true
		}
		if len(c.activePreviewIDs) > 0 {
			delete(c.activePreviewIDs, event.ExternalID)
		}
		if len(c.streamDeltaTypes) > 0 {
			for _, id := range previewsFinishedBy(event) {
				c.rememberFinishedPreview(id)
				delete(c.activePreviewIDs, id)
			}
		}
		return true
	}
	if !maevents.IsStreamDelta(event.EventType) {
		return false
	}
	if len(c.streamDeltaTypes) == 0 {
		return false
	}
	previewType, previewID := streamPreviewTarget(event)
	if _, finished := c.finishedPreviewIDs[previewID]; finished {
		return false
	}
	if event.EventType == previewEventDelta && previewID == "" {
		return true
	}
	if event.EventType == previewEventStart {
		if !c.acceptsPreviewType(previewType) {
			return false
		}
		if _, active := c.activePreviewIDs[previewID]; active {
			return false
		}
		if c.activePreviewIDs == nil {
			c.activePreviewIDs = make(map[string]struct{})
		}
		c.activePreviewIDs[previewID] = struct{}{}
		return true
	}
	_, active := c.activePreviewIDs[previewID]
	return active
}

func previewsFinishedBy(event sessionStreamEvent) []string {
	switch event.EventType {
	case "agent.message", "agent.thinking":
		return []string{event.ExternalID}
	case "span.model_request_end", "system.message":
		var end struct {
			EventIDs []string `json:"event_ids"`
		}
		if json.Unmarshal(event.Payload, &end) != nil {
			return nil
		}
		return end.EventIDs
	default:
		return nil
	}
}

func (c *streamConnection) matches(event sessionStreamEvent) bool {
	if event.PrimaryThread {
		return c.primaryThread
	}
	return event.ThreadExternalID != nil && *event.ThreadExternalID == c.threadID
}

func (c *streamConnection) acceptsPreviewType(eventType string) bool {
	_, ok := c.streamDeltaTypes[eventType]
	return ok
}

func (h *Handler) streamEventsRoute(w http.ResponseWriter, r *http.Request) {
	h.streamEvents(w, r, chi.URLParam(r, "session_id"), "")
}

func (h *Handler) StreamEvents(w http.ResponseWriter, r *http.Request, sessionID string) {
	h.streamEvents(w, r, sessionID, "")
}

func (h *Handler) streamThreadEventsRoute(w http.ResponseWriter, r *http.Request) {
	h.streamEvents(w, r, chi.URLParam(r, "session_id"), chi.URLParam(r, "thread_id"))
}

func (h *Handler) streamEvents(w http.ResponseWriter, r *http.Request, sessionID, threadID string) {
	ctx, cancel := httpapi.StreamContext(r.Context())
	defer cancel()
	r = r.WithContext(ctx)
	deltaTypes, err := requestedStreamDeltaTypes(r)
	if err != nil {
		h.errorAdapter.Write(w, r, invalidRequest(err))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		h.errorAdapter.Write(w, r, streamingUnsupported())
		return
	}
	subscription, err := h.SubscribeEvents(ctx, sessionID, StreamOptions{ThreadID: threadID, AfterEventID: strings.TrimSpace(r.Header.Get("Last-Event-ID")), DeltaTypes: deltaTypes})
	if err != nil {
		h.errorAdapter.Write(w, r, err)
		return
	}
	defer subscription.Close()
	defer httpapi.ObserveSSEStream(ctx, "public")()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		event, err := subscription.receive(ctx, ticker.C)
		if errors.Is(err, ErrStreamHeartbeat) {
			_, _ = io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()
			continue
		}
		if err != nil {
			return
		}
		writeSSE(w, event, subscription.threadID)
		flusher.Flush()
		if event.EventType == "session.deleted" {
			return
		}
	}
}

func requestedStreamDeltaTypes(r *http.Request) (map[string]struct{}, error) {
	values := parseRepeatedQuery(r, "event_deltas[]", "event_deltas")
	if len(values) > 100 {
		return nil, errors.New("event_deltas may contain at most 100 values")
	}
	types := make(map[string]struct{}, len(values))
	for _, value := range values {
		switch value {
		case "agent.message", "agent.thinking":
			types[value] = struct{}{}
		default:
			return nil, errors.New("event_deltas must contain agent.message or agent.thinking")
		}
	}
	return types, nil
}

var sseBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

func writeSSE(w http.ResponseWriter, event sessionStreamEvent, threadID string) {
	isPreview := maevents.IsStreamDelta(event.EventType)
	eventID := event.ExternalID
	if isPreview {
		_, eventID = streamPreviewTarget(event)
	}
	buf := sseBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	if (isPreview || maevents.IsPublicSessionHistoryEvent(event.EventType)) && eventID != "" && !strings.ContainsAny(eventID, "\r\n\x00") {
		buf.WriteString("id: ")
		buf.WriteString(eventID)
		buf.WriteByte('\n')
	} else if isPreview {
		buf.WriteString("id:\n")
	}
	buf.WriteString("event: ")
	buf.WriteString(event.EventType)
	buf.WriteString("\ndata: ")
	if isPreview {
		buf.Write(event.Payload)
	} else {
		buf.Write(eventPayloadForResponse(event.Payload, event.ProcessedAt, threadID))
	}
	buf.WriteString("\n\n")
	_, _ = w.Write(buf.Bytes())
	if buf.Cap() <= 64*1024 {
		sseBufferPool.Put(buf)
	}
}

func streamPreviewTarget(event sessionStreamEvent) (string, string) {
	if event.previewParsed {
		return event.previewType, event.previewID
	}
	var payload struct {
		Event struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"event"`
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return "", ""
	}
	if event.EventType == "event_start" {
		return strings.TrimSpace(payload.Event.Type), strings.TrimSpace(payload.Event.ID)
	}
	return "", strings.TrimSpace(payload.EventID)
}
