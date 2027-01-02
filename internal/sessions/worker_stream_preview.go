package sessions

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

const (
	previewShardCount                  = 64
	previewShardMask                   = previewShardCount - 1
	previewCacheTTL                    = 30 * time.Minute
	maxPreviewMessages                 = 10_000
	maxSeenStreamEvents                = 100_000
	previewEventStart                  = "event_start"
	previewEventDelta                  = "event_delta"
	workerStreamPayloadTypeStreamEvent = "stream_event"
	workerStreamContentBlockThinking   = "thinking"
	workerStreamContentBlockText       = "text"
	workerStreamDeltaText              = "text_delta"
)

type workerPreviewShard struct {
	mu            sync.Mutex
	states        *simplelru.LRU[previewScope, *previewState]
	seen          *simplelru.LRU[seenStreamEventKey, time.Time]
	sessionScopes map[string]map[previewScope]struct{}
	sessionSeen   map[string]map[seenStreamEventKey]struct{}
}

type workerPreviewConverter struct {
	shards [previewShardCount]workerPreviewShard
}

type previewScope struct {
	sessionExternalID string
	codeSessionID     string
	workerEpoch       int64
	rawSessionID      string
	parentToolUseID   string
}

type seenStreamEventKey struct {
	sessionExternalID string
	codeSessionID     string
	workerEpoch       int64
	eventUUID         string
}

type previewBlock struct {
	eventID   string
	eventType string
	updatedAt time.Time
}

type previewState struct {
	messageID string
	blocks    map[int]previewBlock
	updatedAt time.Time
}

type workerStreamPayload struct {
	Type            string            `json:"type"`
	Event           workerStreamEvent `json:"event"`
	SessionID       string            `json:"session_id"`
	ParentToolUseID *string           `json:"parent_tool_use_id"`
	UUID            string            `json:"uuid"`
}

type workerStreamEventType string

const (
	workerStreamEventTypeMessageStart      workerStreamEventType = "message_start"
	workerStreamEventTypeContentBlockStart workerStreamEventType = "content_block_start"
	workerStreamEventTypeContentBlockDelta workerStreamEventType = "content_block_delta"
	workerStreamEventTypeContentBlockStop  workerStreamEventType = "content_block_stop"
	workerStreamEventTypeMessageStop       workerStreamEventType = "message_stop"
)

type workerStreamEvent struct {
	Type         workerStreamEventType    `json:"type"`
	Index        *int                     `json:"index"`
	Message      workerStreamMessage      `json:"message"`
	ContentBlock workerStreamContentBlock `json:"content_block"`
	Delta        workerStreamDelta        `json:"delta"`
}

type workerStreamMessage struct {
	ID string `json:"id"`
}

type workerStreamContentBlock struct {
	Type string `json:"type"`
}

type previewDeltaContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type workerStreamDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type previewStartEventEnvelope struct {
	Type  string                 `json:"type"`
	Event previewStartEventInner `json:"event"`
}

type previewStartEventInner struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type previewDeltaEventEnvelope struct {
	Type    string                 `json:"type"`
	EventID string                 `json:"event_id"`
	Delta   previewDeltaEventInner `json:"delta"`
}

type previewDeltaEventInner struct {
	Type    string              `json:"type"`
	Index   int                 `json:"index"`
	Content previewDeltaContent `json:"content"`
}

func newWorkerPreviewConverter() *workerPreviewConverter {
	c := &workerPreviewConverter{}
	perShardStates := max(1, (maxPreviewMessages+previewShardCount-1)/previewShardCount)
	perShardSeen := max(1, (maxSeenStreamEvents+previewShardCount-1)/previewShardCount)
	for i := range c.shards {
		shard := &c.shards[i]
		shard.sessionScopes = make(map[string]map[previewScope]struct{})
		shard.sessionSeen = make(map[string]map[seenStreamEventKey]struct{})
		shard.states = newWorkerPreviewLRU(perShardStates, func(key previewScope, _ *previewState) {
			if scopes := shard.sessionScopes[key.sessionExternalID]; scopes != nil {
				delete(scopes, key)
				if len(scopes) == 0 {
					delete(shard.sessionScopes, key.sessionExternalID)
				}
			}
		})
		shard.seen = newWorkerPreviewLRU(perShardSeen, func(key seenStreamEventKey, _ time.Time) {
			if seenKeys := shard.sessionSeen[key.sessionExternalID]; seenKeys != nil {
				delete(seenKeys, key)
				if len(seenKeys) == 0 {
					delete(shard.sessionSeen, key.sessionExternalID)
				}
			}
		})
	}
	return c
}

func newWorkerPreviewLRU[K comparable, V any](size int, onEvict func(K, V)) *simplelru.LRU[K, V] {
	cache, err := simplelru.NewLRU[K, V](size, onEvict)
	if err != nil {
		panic(fmt.Sprintf("create worker preview cache: %v", err))
	}
	return cache
}

func (c *workerPreviewConverter) shardFor(sessionID string) *workerPreviewShard {
	return &c.shards[fnv1aShardIndex(sessionID, previewShardMask)]
}

func (c *workerPreviewConverter) convert(message codeSessionStreamFanout) (sessionStreamEvent, bool) {
	payload, ok := decodeWorkerStreamPayload(message.Payload)
	if !ok || !payload.Event.affectsPreview() {
		return sessionStreamEvent{}, false
	}
	shard := c.shardFor(message.SessionExternalID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	now := time.Now().UTC()
	if shard.isDuplicate(message, payload, now) {
		return sessionStreamEvent{}, false
	}
	return shard.applyStreamEvent(message, payload, now)
}

func decodeWorkerStreamPayload(raw json.RawMessage) (workerStreamPayload, bool) {
	var payload workerStreamPayload
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Type != workerStreamPayloadTypeStreamEvent {
		return workerStreamPayload{}, false
	}
	payload.SessionID = strings.TrimSpace(payload.SessionID)
	if payload.ParentToolUseID != nil {
		*payload.ParentToolUseID = strings.TrimSpace(*payload.ParentToolUseID)
	}
	payload.Event.Message.ID = strings.TrimSpace(payload.Event.Message.ID)
	payload.Event.ContentBlock.Type = strings.TrimSpace(payload.Event.ContentBlock.Type)
	return payload, true
}

func (event workerStreamEvent) affectsPreview() bool {
	switch event.Type {
	case workerStreamEventTypeMessageStart:
		return event.Message.ID != ""
	case workerStreamEventTypeContentBlockStart:
		return event.Index != nil && publicPreviewEventType(event.ContentBlock.Type) != ""
	case workerStreamEventTypeContentBlockDelta:
		return event.Index != nil && event.Delta.Type == workerStreamDeltaText && event.Delta.Text != ""
	case workerStreamEventTypeContentBlockStop:
		return event.Index != nil
	case workerStreamEventTypeMessageStop:
		return true
	default:
		return false
	}
}

func (s *workerPreviewShard) isDuplicate(batch codeSessionStreamFanout, payload workerStreamPayload, now time.Time) bool {
	if payload.UUID == "" {
		return false
	}
	key := seenStreamEventKey{
		sessionExternalID: batch.SessionExternalID,
		codeSessionID:     batch.CodeSessionID,
		workerEpoch:       batch.WorkerEpoch,
		eventUUID:         payload.UUID,
	}
	expiresAt, seen := s.seen.Get(key)
	if seen && !expiresAt.Before(now) {
		return true
	}
	s.seen.Add(key, now.Add(previewCacheTTL))
	seenKeys := s.sessionSeen[key.sessionExternalID]
	if seenKeys == nil {
		seenKeys = make(map[seenStreamEventKey]struct{}, 4)
		s.sessionSeen[key.sessionExternalID] = seenKeys
	}
	seenKeys[key] = struct{}{}
	return false
}

func (s *workerPreviewShard) applyStreamEvent(batch codeSessionStreamFanout, payload workerStreamPayload, now time.Time) (sessionStreamEvent, bool) {
	scope := previewScope{
		sessionExternalID: batch.SessionExternalID,
		codeSessionID:     batch.CodeSessionID,
		workerEpoch:       batch.WorkerEpoch,
		rawSessionID:      payload.SessionID,
		parentToolUseID:   optionalString(payload.ParentToolUseID),
	}
	switch payload.Event.Type {
	case workerStreamEventTypeMessageStart:
		s.startPreviewMessage(scope, payload.Event.Message.ID, now)
	case workerStreamEventTypeContentBlockStart:
		return s.startPreviewBlock(batch, payload, scope, now)
	case workerStreamEventTypeContentBlockDelta:
		return s.appendPreviewBlockDelta(batch, payload, scope, now)
	case workerStreamEventTypeContentBlockStop:
		s.stopPreviewBlock(scope, *payload.Event.Index, now)
	case workerStreamEventTypeMessageStop:
		s.deletePreviewState(scope)
	}
	return sessionStreamEvent{}, false
}

func (c *workerPreviewConverter) resetSession(sessionID string) {
	shard := c.shardFor(sessionID)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if scopes := shard.sessionScopes[sessionID]; scopes != nil {
		delete(shard.sessionScopes, sessionID)
		for scope := range scopes {
			shard.states.Remove(scope)
		}
	}
	if seenKeys := shard.sessionSeen[sessionID]; seenKeys != nil {
		delete(shard.sessionSeen, sessionID)
		for key := range seenKeys {
			shard.seen.Remove(key)
		}
	}
}

func (s *workerPreviewShard) startPreviewMessage(scope previewScope, messageID string, now time.Time) {
	s.deletePreviewState(scope)
	s.states.Add(scope, &previewState{
		messageID: messageID,
		blocks:    make(map[int]previewBlock),
		updatedAt: now,
	})
	scopes := s.sessionScopes[scope.sessionExternalID]
	if scopes == nil {
		scopes = make(map[previewScope]struct{}, 1)
		s.sessionScopes[scope.sessionExternalID] = scopes
	}
	scopes[scope] = struct{}{}
}

func (s *workerPreviewShard) startPreviewBlock(batch codeSessionStreamFanout, payload workerStreamPayload, scope previewScope, now time.Time) (sessionStreamEvent, bool) {
	state, found := s.activePreviewState(scope, now)
	eventType := publicPreviewEventType(payload.Event.ContentBlock.Type)
	if !found {
		return sessionStreamEvent{}, false
	}
	index := *payload.Event.Index
	if _, exists := state.blocks[index]; exists {
		return sessionStreamEvent{}, false
	}
	block := previewBlock{
		eventID:   managedagentsevents.StableAssistantEventID(batch.CodeSessionID, state.messageID, index, eventType),
		eventType: eventType,
		updatedAt: now,
	}
	state.blocks[index] = block
	state.updatedAt = now
	ev := previewSessionEvent(batch, payload, now, block.eventID, previewEventStart, eventStartPayload(block))
	ev.previewParsed = true
	ev.previewType = block.eventType
	ev.previewID = block.eventID
	return ev, true
}

func (s *workerPreviewShard) appendPreviewBlockDelta(batch codeSessionStreamFanout, payload workerStreamPayload, scope previewScope, now time.Time) (sessionStreamEvent, bool) {
	state, found := s.activePreviewState(scope, now)
	if !found {
		return sessionStreamEvent{}, false
	}
	index := *payload.Event.Index
	block, found := state.blocks[index]
	if !found || block.eventType != "agent.message" || payload.Event.Delta.Type != workerStreamDeltaText {
		return sessionStreamEvent{}, false
	}
	block.updatedAt = now
	state.blocks[index] = block
	state.updatedAt = now
	content := previewDeltaContent{Type: "text", Text: payload.Event.Delta.Text}
	payloadJSON := eventDeltaPayload(block.eventID, content)
	ev := previewSessionEvent(batch, payload, now, block.eventID, previewEventDelta, payloadJSON)
	ev.previewParsed = true
	ev.previewID = block.eventID
	return ev, true
}

func (s *workerPreviewShard) activePreviewState(scope previewScope, now time.Time) (*previewState, bool) {
	state, found := s.states.Get(scope)
	if !found {
		return nil, false
	}
	cutoff := now.Add(-previewCacheTTL)
	if state.updatedAt.Before(cutoff) {
		s.deletePreviewState(scope)
		return nil, false
	}
	for index, block := range state.blocks {
		if block.updatedAt.Before(cutoff) {
			delete(state.blocks, index)
		}
	}
	return state, true
}

func (s *workerPreviewShard) stopPreviewBlock(scope previewScope, index int, now time.Time) {
	if state, found := s.activePreviewState(scope, now); found {
		if _, exists := state.blocks[index]; !exists {
			return
		}
		delete(state.blocks, index)
	}
}

func (s *workerPreviewShard) deletePreviewState(scope previewScope) {
	s.states.Remove(scope)
}

func previewSessionEvent(batch codeSessionStreamFanout, source workerStreamPayload, processedAt time.Time, externalID, eventType string, payload json.RawMessage) sessionStreamEvent {
	event := sessionStreamEvent{
		ExternalID:        externalID,
		WorkspaceUUID:     batch.WorkspaceUUID,
		SessionExternalID: batch.SessionExternalID,
		PrimaryThread:     true,
		EventType:         eventType,
		Payload:           payload,
		ProcessedAt:       processedAt,
	}
	if parentToolUseID := optionalString(source.ParentToolUseID); parentToolUseID != "" {
		threadID := managedagentsevents.ClaudeTaskThreadID(batch.CodeSessionID, parentToolUseID)
		event.PrimaryThread = false
		event.ThreadExternalID = &threadID
	}
	return event
}

func eventStartPayload(block previewBlock) json.RawMessage {
	payload, _ := json.Marshal(previewStartEventEnvelope{
		Type:  previewEventStart,
		Event: previewStartEventInner{Type: block.eventType, ID: block.eventID},
	})
	return payload
}

func eventDeltaPayload(eventID string, content previewDeltaContent) json.RawMessage {
	payload, _ := json.Marshal(previewDeltaEventEnvelope{
		Type:    previewEventDelta,
		EventID: eventID,
		Delta: previewDeltaEventInner{
			Type:    "content_delta",
			Index:   0,
			Content: content,
		},
	})
	return payload
}

func publicPreviewEventType(blockType string) string {
	switch blockType {
	case workerStreamContentBlockThinking, "redacted_thinking":
		return "agent.thinking"
	case workerStreamContentBlockText:
		return "agent.message"
	default:
		return ""
	}
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
