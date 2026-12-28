package tooleval

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

type Event struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Call
	Ref    string `json:"tool_use_id"`
	Empty  bool   `json:"empty,omitempty"`
	Failed bool   `json:"is_error"`
}

type Result struct {
	Passed        bool   `json:"passed"`
	Trajectory    bool   `json:"trajectory"`
	Contract      bool   `json:"contract"`
	Allowed       bool   `json:"allowed"`
	Outcome       bool   `json:"outcome"`
	WithinBudget  bool   `json:"within_budget"`
	AnswerOK      bool   `json:"answer_ok"`
	Calls         int    `json:"calls"`
	Failures      int    `json:"failures"`
	Invalid       []int  `json:"invalid,omitempty"`
	RecoverySteps []int  `json:"recovery_steps,omitempty"`
	FirstTool     string `json:"first_tool,omitempty"`
}

type attempt struct {
	call   Call
	empty  bool
	failed bool
	after  int
}

func collect(events []Event) ([]attempt, error) {
	pending := make(map[string]int)
	var attempts []attempt
	for _, e := range events {
		switch e.Type {
		case "agent.tool_use":
			if _, exists := pending[e.ID]; exists || e.ID == "" || len(attempts) >= 512 {
				return nil, errors.New("duplicate, missing or excessive tool calls")
			}
			pending[e.ID] = len(attempts)
			attempts = append(attempts, attempt{call: e.Call})
		case "agent.tool_result":
			i, ok := pending[e.Ref]
			if !ok || attempts[i].after != 0 {
				return nil, errors.New("orphan or duplicate tool result")
			}
			attempts[i].failed = e.Failed
			attempts[i].empty = e.Empty
			attempts[i].after = len(attempts)
		case "agent.mcp_tool_use", "agent.custom_tool_use", "session.error":
			return nil, errors.New("unexpected tool or session error in sandbox evaluation")
		}
	}
	for _, a := range attempts {
		if a.after == 0 {
			return nil, errors.New("incomplete tool result")
		}
	}
	return attempts, nil
}

func recovery(a attempt, attempts []attempt) int {
	for i, b := range attempts[a.after:] {
		if !b.failed && (!b.empty || a.call.Name != "Glob") && b.call.Name == a.call.Name {
			return i + 1
		}
	}
	return 0
}

func (r Rule) Score(events []Event, answer string) (Result, error) {
	c, err := Load()
	if err != nil {
		return Result{}, err
	}
	events = slices.Clone(events)
	for i := range events {
		if name := c.public[events[i].Name]; name != "" {
			events[i].Name = name
		}
	}
	attempts, err := collect(events)
	if err != nil {
		return Result{}, err
	}
	s := Result{Allowed: true, Outcome: true, AnswerOK: r.Answer == "" || r.Answer == answer, Calls: len(attempts), WithinBudget: r.MaxCalls == 0 || len(attempts) <= r.MaxCalls}
	calls := make([]Call, len(attempts))
	for i, a := range attempts {
		calls[i] = a.call
		if i == 0 {
			s.FirstTool = a.call.Name
		}
		if !normalize(&calls[i]) || !c.valid(calls[i]) {
			s.Invalid = append(s.Invalid, i+1)
		}
		if slices.Contains(r.Forbidden, a.call.Name) {
			s.Allowed = false
		}
		if a.failed || r.EmptyFirst && a.empty && a.call.Name == "Glob" {
			s.Failures++
			steps := recovery(a, attempts)
			s.RecoverySteps = append(s.RecoverySteps, steps)
			if steps == 0 || r.RequireRecovery > 0 && steps > r.RequireRecovery {
				s.Outcome = false
			}
		}
	}
	s.Outcome = r.outcome(s, attempts)
	s.Contract = len(s.Invalid) == 0
	s.Trajectory = r.match(calls)
	s.Passed = s.Trajectory && s.Contract && s.Allowed && s.Outcome && s.WithinBudget && s.AnswerOK
	return s, nil
}

func DecodeEvent(id, kind string, payload json.RawMessage) (Event, error) {
	var e Event
	if kind == "agent.tool_use" || kind == "agent.tool_result" {
		if err := json.Unmarshal(payload, &e); err != nil {
			return Event{}, err
		}
	}
	if kind == "agent.tool_result" {
		var result struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(payload, &result); err != nil {
			return Event{}, err
		}
		e.Empty = EmptyResult(result.Content)
	}
	if id != "" {
		e.ID = id
	}
	e.Type = kind
	return e, nil
}

func (r Rule) triggered(attempts []attempt) bool {
	for _, a := range attempts {
		if a.call.Name != r.Calls[0].Name {
			continue
		}
		call := a.call
		return normalize(&call) && r.compatible(call, r.Calls[0]) && (a.failed || r.EmptyFirst && a.empty)
	}
	return false
}

func EmptyResult(raw json.RawMessage) bool {
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 1 {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(blocks[0].Text))
	return text == "" || text == "[]" || strings.HasPrefix(text, "no files") || strings.HasPrefix(text, "no match")
}

func (r Rule) outcome(s Result, attempts []attempt) bool {
	if r.ExpectEmpty {
		return s.Outcome && len(attempts) > 0 && attempts[len(attempts)-1].empty
	}
	if r.ExpectError {
		return len(attempts) > 0 && s.Failures == 1 && attempts[len(attempts)-1].failed
	}
	return s.Outcome && (r.RequireRecovery == 0 || len(r.Calls) > 0 && r.triggered(attempts))
}
