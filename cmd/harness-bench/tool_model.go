package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type modelPart struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   operation       `json:"input"`
	ToolID  string          `json:"tool_use_id"`
	Content json.RawMessage `json:"content"`
	Failed  bool            `json:"is_error"`
}

func (s *simulator) modelTrial(messages []message) *trial {
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		hit := marker.FindSubmatch(m.Content)
		if len(hit) == 0 {
			continue
		}
		if v, ok := s.active.Load(string(hit[1])); ok {
			return v.(*trial)
		}
	}
	return nil
}

func toolHistory(p plan, messages []message) (int, error) {
	calls := make(map[string]operation)
	results := make(map[string]bool)
	count := 0
	for _, m := range messages {
		count += strings.Count(string(m.Content), p.Inputs[0])
		var parts []modelPart
		if len(m.Content) > 0 && m.Content[0] == '"' {
			continue
		}
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return 0, err
		}
		for _, part := range parts {
			switch part.Type {
			case "tool_use":
				if _, ok := calls[part.ID]; ok || m.Role != "assistant" || part.Name != p.remoteTool() {
					return 0, errors.New("invalid tool use")
				}
				calls[part.ID] = part.Input
			case "tool_result":
				op, ok := calls[part.ToolID]
				if !ok || results[part.ToolID] || m.Role != "user" {
					return 0, errors.New("orphan or duplicate model result")
				}
				unknown := unknownToolResult(p.Fault) && len(results) == 0
				if part.Failed != (unknown || p.Fault == "F08-deny") {
					return 0, errors.New("model result status mismatch")
				}
				if unknown && !strings.Contains(string(part.Content), "outcome is unknown") {
					return 0, errors.New("missing outcome uncertainty")
				}
				if !part.Failed && !strings.Contains(string(part.Content), p.resultText(op.ID)) {
					return 0, errors.New("wrong operation result")
				}
				results[part.ToolID] = true
			}
		}
	}
	if count != 1 || len(results) != len(calls) || p.Fault == "F10" && len(results) == 1 {
		return 0, errors.New("incomplete tool history")
	}
	return len(results), nil
}

func (s *simulator) toolModel(w http.ResponseWriter, t *trial, messages []message, available bool) {
	n, err := toolHistory(t.plan, messages)
	if err == nil && !available && (n == 0 || t.Fault != "tool-disconnect") {
		err = errors.New("MCP tool missing in model request")
	}
	if err != nil {
		s.log.fail(err)
		w.WriteHeader(400)
		return
	}
	s.log.add("observations", t.ID, fmt.Sprintf("model received %d tool results", n))
	sendToolReply(w, t, n)
}
func sendToolReply(w http.ResponseWriter, t *trial, n int) {
	send := func(kind string, payload map[string]any) {
		payload["type"] = kind
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_%d", t.ID, n), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	reason := "end_turn"
	if n == 0 || t.Fault == "F09-idempotent" && n == 1 {
		reason = "tool_use"
		ops := []operation{{ID: t.ID + "-a"}}
		if t.Fault == "F10" {
			ops = append(ops, operation{ID: t.ID + "-b"})
		}
		if t.batchCase() {
			ops = make([]operation, batchSize)
		}
		if t.Fault == "F09-idempotent" {
			ops[0].Key = "once-" + t.ID
		}
		for i, op := range ops {
			id := fmt.Sprintf("toolu_%s_%d", t.ID, n+i)
			args, _ := json.Marshal(op)
			name := t.remoteTool()
			if t.compactCase() || strings.HasPrefix(t.Fault, "sandbox-") {
				name, args = t.sandboxInput()
				if t.batchCase() && i < batchReads {
					name, args = t.readInput(i)
				}
			}
			if t.Fault == "F13" {
				name = "subagent"
				args, _ = json.Marshal(map[string]string{"description": "Child", "prompt": "CHILD-" + t.Inputs[0]})
			}
			send("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": struct{}{}}})
			send("content_block_delta", map[string]any{"index": i, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(args)}})
			send("content_block_stop", map[string]any{"index": i})
		}
	} else {
		send("content_block_start", map[string]any{"index": 0, "content_block": block{Type: "text"}})
		send("content_block_delta", map[string]any{"index": 0, "delta": block{Type: "text_delta", Text: t.Expected[0]}})
		send("content_block_stop", map[string]any{"index": 0})
	}
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": reason}, "usage": map[string]int{"output_tokens": 5}})
	send("message_stop", map[string]any{})
}
