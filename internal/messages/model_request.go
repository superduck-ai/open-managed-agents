package messages

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type responseObservation struct {
	chat            *chatObservation
	firstTokenAt    time.Time
	publishThinking func(string, int) bool
	finishThinking  func(string, int)
	thinkingStarted map[int]bool
	onComplete      func()
	request         *codesessions.ModelRequest
	result          codesessions.ModelRequestResult
	streaming       bool
	buffer          []byte
	line            []byte
	malformed       bool
	complete        bool
	messageID       string
	blocks          map[int]*responseContentBlock
	contentBytes    int
	stopReason      string
}

type responseMessage struct {
	ID         string                         `json:"id"`
	Type       string                         `json:"type"`
	Usage      codesessions.ModelRequestUsage `json:"usage"`
	Content    []responseContentBlock         `json:"content"`
	StopReason string                         `json:"stop_reason"`
}

type responseContentBlock struct {
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	Text        string            `json:"text"`
	Thinking    string            `json:"thinking"`
	Name        string            `json:"name"`
	Input       jsonv1.RawMessage `json:"input"`
	PartialJSON string            `json:"partial_json"`
	StopReason  string            `json:"stop_reason"`
	textBuffer  strings.Builder
	inputBuffer strings.Builder
}

type responseStreamEvent struct {
	Type         string                         `json:"type"`
	Message      responseMessage                `json:"message"`
	Usage        codesessions.ModelRequestUsage `json:"usage"`
	Index        int                            `json:"index"`
	ContentBlock responseContentBlock           `json:"content_block"`
	Delta        responseContentBlock           `json:"delta"`
}

func (h *Handler) beginModelRequest(r *http.Request, principal auth.Principal, model string) (*codesessions.ModelRequest, error) {
	if principal.CodeSessionExternalID == "" {
		return nil, nil
	}
	if principal.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
		id, err := uuid.Parse(r.Header.Get(sessioncontract.HarnessTurnHeader))
		if err != nil || (principal.HarnessTurnUUID != "" && principal.HarnessTurnUUID != id.String()) {
			return nil, db.ErrWorkerEpochMismatch
		}
		lease := db.HarnessTurnLease{
			Ref: db.HarnessTurnRef{
				UUID:             id.String(),
				OrganizationUUID: principal.OrganizationUUID,
				WorkspaceUUID:    principal.WorkspaceUUID,
				SessionUUID:      principal.PublicSessionUUID,
				ThreadUUID:       principal.HarnessThreadUUID,
			},
			CodeSessionUUID: principal.CodeSessionUUID, Epoch: principal.WorkerEpoch,
		}
		return h.codeSessions.BeginHarnessModelRequest(r.Context(), lease, principal.PublicSessionExternalID, principal.CodeSessionExternalID, model)
	}
	return h.codeSessions.BeginModelRequest(r.Context(), principal.WorkspaceUUID, principal.PublicSessionExternalID,
		principal.CodeSessionExternalID, strings.TrimSpace(r.Header.Get("X-Claude-Code-Agent-Id")), model)
}

func (h *Handler) proxyModelRequest(w http.ResponseWriter, r, upstream *http.Request, request *codesessions.ModelRequest, call *modelCall) {
	observation := &responseObservation{request: request}
	call.observation = observation
	workerStream := r.Header.Get(sessioncontract.HarnessModelStreamHeader)
	workerOwnsStream := request != nil && request.IsHarness()
	if r.URL.Path == "/v1/chat/completions" {
		observation.chat = &chatObservation{}
	}
	if request != nil {
		purpose := strings.TrimSpace(r.Header.Get("X-OMA-Model-Purpose"))
		request.SuppressPublicOutput = purpose == "compaction" || purpose == "session-title"
		// Claude Code copies this header to assistant.request_id, including HTTP errors.
		w.Header().Set("Request-Id", request.StartID)
		// A forwarded Accept-Encoding disables Transport decompression and hides the frames from the observer.
		upstream.Header.Del("Accept-Encoding")
		if workerOwnsStream {
			defer func() {
				if r.Context().Err() != nil && !observation.complete {
					h.finishModelRequest(r.Context(), observation)
				}
			}()
		} else {
			h.publishModelStreamEvents(r.Context(), observation)
			defer observation.onComplete()
		}
	}
	response, err := h.client.Do(upstream)
	if err != nil {
		observation.result.ErrorType = "transport_error"
		h.logger.ErrorContext(r.Context(), "proxy messages upstream request", "error", err)
		httpapi.WriteError(w, r, upstreamUnavailableError())
		return
	}
	call.received(response.StatusCode)
	defer response.Body.Close()
	if request != nil {
		observation.result.UpstreamRequestID = response.Header.Get("Request-Id")
		if observation.result.UpstreamRequestID == "" {
			observation.result.UpstreamRequestID = response.Header.Get("X-Request-Id")
		}
		if response.StatusCode == http.StatusUnauthorized {
			observation.result.ErrorType = "http_error"
			w.Header().Set("X-Should-Retry", "false")
			httpapi.WriteError(w, r, upstreamAuthenticationRejectedError())
			return
		}
		w.Header().Del("Request-Id")
		response.Header.Set("Request-Id", request.StartID)
		observation.streaming = strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream")
		if workerOwnsStream && observation.streaming {
			response.Header.Del("Content-Length")
		}
		if response.StatusCode >= 400 {
			observation.result.ErrorType = "http_error"
		}
		response.Body = &observedResponseBody{Reader: io.TeeReader(response.Body, observation), Closer: response.Body}
	}
	if err := writeProxyResponse(w, response); err != nil {
		if httpapi.ClientGone(r) {
			observation.result.ErrorType = "cancelled"
			return
		}
		observation.result.ErrorType = "stream_error"
		h.logger.ErrorContext(r.Context(), "stream Messages upstream response", "error", err)
	}
	if workerOwnsStream && observation.streaming && r.Context().Err() == nil {
		writeHarnessModelFacts(w, observation, workerStream)
	}
}

func writeHarnessModelFacts(w http.ResponseWriter, observation *responseObservation, streamKey string) {
	observation.finish()
	facts := codesessions.HarnessModelFacts{
		EndedAt: observation.result.EndedAt, Usage: observation.result.Usage,
		UpstreamRequestID: observation.result.UpstreamRequestID, ErrorType: observation.result.ErrorType,
	}
	raw, err := json.Marshal(facts)
	if err == nil {
		_, _ = fmt.Fprintf(w, "\n%s%s %s\n\n", sessioncontract.HarnessModelFactsComment, streamKey, base64.RawURLEncoding.EncodeToString(raw))
	}
}

func (h *Handler) publishModelStreamEvents(ctx context.Context, observation *responseObservation) {
	request := observation.request
	observation.publishThinking = func(messageID string, index int) bool {
		if err := h.codeSessions.StartModelThinking(ctx, request, messageID, index); err != nil {
			h.logger.ErrorContext(ctx, "publish thinking preview", "model_request_start_id", request.StartID, "error", err)
			return false
		}
		return true
	}
	observation.finishThinking = func(messageID string, index int) {
		if err := h.codeSessions.EndModelThinking(ctx, request, messageID, index); err != nil && !errors.Is(err, db.ErrWorkerEpochMismatch) {
			h.logger.WarnContext(ctx, "publish completed thinking block", "model_request_start_id", request.StartID, "error", err)
		}
	}
	observation.onComplete = sync.OnceFunc(func() { h.finishModelRequest(ctx, observation) })
}

type observedResponseBody struct {
	io.Reader
	io.Closer
}

func (h *Handler) finishModelRequest(ctx context.Context, observation *responseObservation) {
	observation.finish()
	if ctx.Err() != nil && !observation.complete {
		observation.result.ErrorType = "cancelled"
	}
	// End must survive client cancellation, but cannot hold a handler indefinitely.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for {
		err := h.codeSessions.EndModelRequest(cleanup, observation.request, observation.result)
		if err == nil || errors.Is(err, db.ErrWorkerEpochMismatch) {
			return
		}
		select {
		case <-cleanup.Done():
			h.logger.ErrorContext(cleanup, "persist model request end", "model_request_start_id", observation.request.StartID, "error", err)
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (o *responseObservation) Write(data []byte) (int, error) {
	// ponytail: observe at most 4 MiB per frame (or JSON response); larger
	// payloads keep forwarding and close with observation_limit. Use a token
	// decoder if providers need larger non-streaming responses.
	const maxFrameBytes = 4 * 1024 * 1024
	if o.malformed || o.complete {
		return len(data), nil
	}
	if !o.streaming {
		if len(o.buffer)+len(data) > maxFrameBytes {
			o.malformed = true
			o.result.ErrorType = "observation_limit"
			o.buffer = nil
		} else {
			o.buffer = append(o.buffer, data...)
		}
		return len(data), nil
	}
	for _, b := range data {
		if b != '\n' {
			o.line = append(o.line, b)
			if len(o.buffer)+len(o.line) > maxFrameBytes {
				o.malformed = true
				o.result.ErrorType = "observation_limit"
				o.buffer = nil
				o.line = nil
				break
			}
			continue
		}
		line := bytes.TrimSuffix(o.line, []byte{'\r'})
		if len(line) == 0 {
			if len(o.buffer) > 0 {
				o.observeFrame(o.buffer)
				o.buffer = o.buffer[:0]
			}
		} else if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			value = bytes.TrimPrefix(value, []byte{' '})
			o.buffer = append(o.buffer, value...)
			o.buffer = append(o.buffer, '\n')
		}
		o.line = o.line[:0]
	}
	return len(data), nil
}

func (o *responseObservation) observeFrame(data []byte) {
	if o.chat != nil {
		o.chat.observe(o, data)
		return
	}
	var event responseStreamEvent
	if err := json.Unmarshal(data, &event); err != nil {
		o.malformed = true
		return
	}
	switch event.Type {
	case "message_start":
		if o.messageID != "" {
			o.malformed = true
			return
		}
		o.messageID = event.Message.ID
		o.result.Usage = event.Message.Usage
		o.blocks = make(map[int]*responseContentBlock)
		o.thinkingStarted = make(map[int]bool)
	case "content_block_start":
		if o.blocks == nil || o.messageID == "" || event.Index < 0 || o.blocks[event.Index] != nil {
			o.malformed = true
			return
		}
		block := event.ContentBlock
		block.textBuffer.WriteString(block.Text)
		o.contentBytes += len(block.Text) + len(block.Thinking) + len(block.Input)
		if o.contentBytes > 4*1024*1024 {
			o.malformed = true
			o.result.ErrorType = "observation_limit"
			return
		}
		block.Thinking = ""
		o.blocks[event.Index] = &block
		o.addEventID(event.Index, block.Type)
		if (block.Type == "thinking" || block.Type == "redacted_thinking") && o.publishThinking != nil {
			o.thinkingStarted[event.Index] = o.publishThinking(o.messageID, event.Index)
		}
		if event.ContentBlock.Type == "tool_use" && event.ContentBlock.ID != "" {
			o.result.ToolUseIDs = append(o.result.ToolUseIDs, event.ContentBlock.ID)
		}
	case "content_block_delta":
		o.observeContentDelta(event)
	case "content_block_stop":
		o.observeContentBlockStop(event.Index)
	case "message_delta":
		mergeRequestUsage(&o.result.Usage, event.Usage)
		if event.Delta.StopReason != "" {
			o.stopReason = event.Delta.StopReason
		}
	case "message_stop":
		if o.messageID == "" {
			o.malformed = true
		}
		for _, index := range slices.Sorted(maps.Keys(o.blocks)) {
			block := o.blocks[index]
			block.Text = block.textBuffer.String()
			o.addMessage(index, *block)
		}
		o.complete = true
		o.result.EndedAt = time.Now().UTC().Truncate(time.Microsecond)
		if o.onComplete != nil {
			o.onComplete()
		}
	case "error":
		o.result.ErrorType = "provider_error"
		if o.onComplete != nil {
			o.onComplete()
		}
	}
}

func (o *responseObservation) observeContentBlockStop(index int) {
	block := o.blocks[index]
	if o.finishThinking == nil || o.malformed || o.complete || o.result.ErrorType != "" || block == nil {
		return
	}
	if block.Type == "thinking" || block.Type == "redacted_thinking" {
		o.finishThinking(o.messageID, index)
	}
}

func (o *responseObservation) markFirstToken() {
	if o.firstTokenAt.IsZero() {
		o.firstTokenAt = time.Now()
	}
}

func (o *responseObservation) observeContentDelta(event responseStreamEvent) {
	if event.Delta.Type != "text_delta" && event.Delta.Type != "input_json_delta" && event.Delta.Type != "thinking_delta" {
		return
	}
	o.markFirstToken()
	o.contentBytes += len(event.Delta.Text) + len(event.Delta.Thinking) + len(event.Delta.PartialJSON)
	if o.contentBytes > 4*1024*1024 {
		o.malformed = true
		o.result.ErrorType = "observation_limit"
		return
	}
	block := o.blocks[event.Index]
	if block == nil {
		o.malformed = true
		return
	}
	if event.Delta.Type == "text_delta" {
		block.textBuffer.WriteString(event.Delta.Text)
	} else if event.Delta.Type == "input_json_delta" {
		block.inputBuffer.WriteString(event.Delta.PartialJSON)
	}
}

func (o *responseObservation) addEventID(index int, blockType string) {
	if o.messageID == "" {
		o.malformed = true
		return
	}
	if blockType == "tool_use" || blockType == "server_tool_use" {
		return
	}
	eventType := "agent.message"
	if blockType == "thinking" || blockType == "redacted_thinking" {
		eventType = "agent.thinking"
	}
	o.result.EventIDs = append(o.result.EventIDs, maevents.StableAssistantEventID(o.request.CodeSessionID, o.messageID, index, eventType))
}

func (o *responseObservation) finish() {
	if o.chat != nil && !o.complete && !o.malformed && o.result.ErrorType == "" && o.chat.finishReason != "" {
		o.chat.complete(o)
	}
	if !o.streaming && !o.complete && !o.malformed && (o.result.ErrorType == "" || o.result.ErrorType == "stream_error") {
		var message responseMessage
		if err := json.Unmarshal(o.buffer, &message); err != nil || message.ID == "" || message.Type != "message" {
			o.malformed = true
		} else {
			o.messageID = message.ID
			o.result.Usage = message.Usage
			o.stopReason = message.StopReason
			for index, block := range message.Content {
				o.addEventID(index, block.Type)
				o.addMessage(index, block)
				if block.Type == "tool_use" && block.ID != "" {
					o.result.ToolUseIDs = append(o.result.ToolUseIDs, block.ID)
				}
			}
			o.complete = true
		}
	}
	if o.result.EndedAt.IsZero() {
		o.result.EndedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	if o.result.ErrorType == "" {
		switch {
		case o.malformed:
			o.result.ErrorType = "invalid_response"
		case !o.complete:
			o.result.ErrorType = "incomplete_response"
		}
	}
}

func (o *responseObservation) addMessage(index int, block responseContentBlock) {
	message := codesessions.ModelRequestMessage{Type: "agent.message"}
	switch block.Type {
	case "tool_use":
		o.addToolUse(block)
		return
	case "thinking", "redacted_thinking":
		message.Type = "agent.thinking"
	case "text":
		message.Content = []codesessions.ModelRequestContent{{Type: "text", Text: &block.Text}}
	case "redacted":
		message.Content = []codesessions.ModelRequestContent{{Type: "redacted"}}
	default:
		return
	}
	message.ID = maevents.StableAssistantEventID(o.request.CodeSessionID, o.messageID, index, message.Type)
	o.result.Messages = append(o.result.Messages, message)
}

type unparsedToolInput struct {
	Raw    string `json:"raw"`
	Length int    `json:"len"`
}

func (o *responseObservation) addToolUse(block responseContentBlock) {
	if block.ID == "" || block.Name == "" {
		o.malformed = true
		return
	}
	input := block.Input
	if block.inputBuffer.Len() > 0 {
		input = jsonv1.RawMessage(block.inputBuffer.String())
	}
	var fields map[string]jsonv1.RawMessage
	rejected := jsonv1.Unmarshal(input, &fields) != nil || fields == nil
	if rejected {
		o.malformed = true
		raw := string(input)
		length := 0
		for _, character := range raw {
			length += utf16.RuneLen(character)
		}
		input, _ = jsonv1.Marshal(struct {
			Value unparsedToolInput `json:"__unparsedToolInput"`
		}{Value: unparsedToolInput{Raw: raw, Length: length}})
	}
	o.result.ToolUses = append(o.result.ToolUses, codesessions.ModelRequestToolUse{ID: block.ID, Name: block.Name, Input: input, InputRejected: rejected})
}

func mergeRequestUsage(target *codesessions.ModelRequestUsage, delta codesessions.ModelRequestUsage) {
	if delta.ServerToolUse != nil {
		if target.ServerToolUse == nil {
			target.ServerToolUse = new(codesessions.ModelRequestServerToolUsage)
		}
		target.ServerToolUse.WebSearchRequests = cmp.Or(delta.ServerToolUse.WebSearchRequests, target.ServerToolUse.WebSearchRequests)
		target.ServerToolUse.WebFetchRequests = cmp.Or(delta.ServerToolUse.WebFetchRequests, target.ServerToolUse.WebFetchRequests)
	}
	if delta.CacheCreation != nil {
		if target.CacheCreation == nil {
			target.CacheCreation = new(codesessions.ModelRequestCacheUsage)
		}
		target.CacheCreation.Ephemeral5mInputTokens = cmp.Or(delta.CacheCreation.Ephemeral5mInputTokens, target.CacheCreation.Ephemeral5mInputTokens)
		target.CacheCreation.Ephemeral1hInputTokens = cmp.Or(delta.CacheCreation.Ephemeral1hInputTokens, target.CacheCreation.Ephemeral1hInputTokens)
	}
	target.InputTokens = cmp.Or(delta.InputTokens, target.InputTokens)
	target.OutputTokens = cmp.Or(delta.OutputTokens, target.OutputTokens)
	target.CacheCreationInputTokens = cmp.Or(delta.CacheCreationInputTokens, target.CacheCreationInputTokens)
	target.CacheReadInputTokens = cmp.Or(delta.CacheReadInputTokens, target.CacheReadInputTokens)
}

func (o *responseObservation) timeToFirstToken(startedAt time.Time) time.Duration {
	if o.firstTokenAt.IsZero() {
		return 0
	}
	return o.firstTokenAt.Sub(startedAt)
}
