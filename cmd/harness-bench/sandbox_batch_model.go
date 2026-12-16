package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (p plan) batchID(i int) string { return fmt.Sprintf("toolu_%s_%d", p.ID, i) }

func (p plan) batchFailed(i int) bool {
	return p.Fault == batchCancel && i > 0 || i == 1 && (p.Fault == batchFailure || p.Fault == batchLoss)
}

func (p plan) value(i int) string {
	if p.Fault == batchCancel && i > 0 {
		return "Tool execution was interrupted"
	}
	if i == 1 {
		switch p.Fault {
		case batchFailure:
			return "missing-" + p.ID
		case batchLoss:
			return "outcome is unknown"
		}
	}
	if i == batchReads {
		return "applied-" + p.ID
	}
	return fmt.Sprintf("read-%s-%d", p.ID, i)
}

func (p plan) batchHistory(messages []message) (int, error) {
	uses := map[string]int{}
	results := map[string]bool{}
	for _, m := range messages {
		if !strings.HasPrefix(string(m.Content), "[") {
			continue
		}
		var parts []modelPart
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return 0, err
		}
		for _, part := range parts {
			switch part.Type {
			case "tool_use":
				i := len(uses)
				if i >= batchSize || m.Role != "assistant" || part.ID != p.batchID(i) {
					return 0, fmt.Errorf("unexpected batch tool %s", part.ID)
				}
				uses[part.ID] = i
			case "tool_result":
				i, ok := uses[part.ToolID]
				if !ok || results[part.ToolID] || m.Role != "user" || part.Failed != p.batchFailed(i) || !strings.Contains(string(part.Content), p.value(i)) {
					return 0, fmt.Errorf("unexpected model result %s %s", part.ToolID, part.Content)
				}
				results[part.ToolID] = true
			}
		}
	}
	if len(uses) != len(results) || len(results) > 0 && (len(results) != batchSize || p.Fault == batchCancel) {
		return 0, errors.New("premature batch continuation")
	}
	return len(results), nil
}

func (s *simulator) batchModel(w http.ResponseWriter, t *trial, messages []message) {
	n, err := t.batchHistory(messages)
	if err != nil {
		s.log.fail(err)
		w.WriteHeader(400)
		return
	}
	sendToolReply(w, t, n)
}
