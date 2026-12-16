package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func (p plan) checkpoint() string { return "SUMMARY-" + p.Inputs[0] + "-write-confirmed-" + p.ID }

func (s *simulator) compactModel(w http.ResponseWriter, r *http.Request, t *trial, messages []message) {
	data, _ := json.Marshal(messages)
	text := string(data)
	reject := func(reason string) {
		s.log.fail(errors.New(reason))
		s.log.add("observations", t.ID, reason)
		w.WriteHeader(400)
	}
	saved := int(t.compactSaved.Load())
	if strings.Contains(text, "CONTEXT CHECKPOINT COMPACTION") {
		round := saved + 1
		if round > t.rounds() || !t.validSummaryRequest(text, round) {
			reject(fmt.Sprintf("invalid summary input round %d", round))
			return
		}
		t.attempts.Add(1)
		if round == t.rounds() && t.Fault != compactCommit {
			t.events <- probe.Event{Point: "summary"}
			if !t.barrier(r.Context()) {
				return
			}
		}
		s.sendAnswer(w, r, t, t.ID, t.roundSummary(round))
		return
	}
	i := compactPrefix + int(t.resumed.Load())
	if saved > 0 && i < boundary(saved+1) {
		if i >= len(t.Inputs) || !t.validWindow(text, saved, i, false) {
			reject(fmt.Sprintf("invalid compacted request after %d at %d", saved, i))
			return
		}
		t.resumed.Add(1)
		s.sendAnswer(w, r, t, t.ID, t.Expected[i])
		return
	}
	if saved > 0 || strings.Contains(text, t.Inputs[compactPrefix]) {
		if saved > 0 && !t.validWindow(text, saved, i, false) {
			reject("invalid history before overflow")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`)
		return
	}
	if !strings.Contains(text, "tool_use") {
		sendToolReply(w, t, 0)
		return
	}
	for i := compactPrefix - 1; i >= 0; i-- {
		if strings.Contains(text, t.Inputs[i]) && strings.Count(text, "applied-"+t.ID) == 1 {
			s.sendAnswer(w, r, t, t.ID, t.Expected[i])
			return
		}
	}
	reject("missing warmup write result")
}

func (p plan) validPrefix(text string) error {
	for i := range compactPrefix {
		if strings.Count(text, p.Inputs[i]) != 1 || strings.Count(text, p.Expected[i]) != 1 {
			return fmt.Errorf("incomplete summary prefix %d (inputs %d outputs %d)", i, strings.Count(text, p.Inputs[i]), strings.Count(text, p.Expected[i]))
		}
	}
	if strings.Count(text, p.batchID(0)) != 2 || strings.Count(text, "applied-"+p.ID) != 1 || strings.Contains(text, p.Inputs[compactPrefix+1]) {
		return errors.New("summary tool chain or pending input mismatch")
	}
	return nil
}

func (p *compactProof) history(t plan, events []event) error {
	if err := checkSandboxEvents(t, events); err != nil {
		return err
	}
	ids := compactIDs(events)
	p.Events = append(p.Events, len(ids))
	if t.Fault == compactCommit && !slices.Equal(ids, p.CommittedEvents) {
		return errors.New("compaction event identity changed")
	}
	return nil
}

func compactIDs(events []event) []string {
	var ids []string
	for _, e := range events {
		if e.Type == "agent.thread_context_compacted" {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

func distinctCompactIDs(ids []string, n int) bool {
	if len(ids) != n {
		return false
	}
	for i, id := range ids {
		if id == "" || slices.Contains(ids[:i], id) {
			return false
		}
	}
	return true
}

func (p *compactProof) valid(t plan) bool {
	if p == nil || p.Prefix < 2*compactPrefix || p.Through != p.Prefix || p.WriteUUID == "" || !p.validRounds(t) {
		return false
	}
	if t.Fault == compactCommit && !distinctCompactIDs(p.CommittedEvents, t.rounds()) {
		return false
	}
	want := int32(t.rounds())
	if t.Fault == compactCrash {
		want++
	}
	return p.Digest == t.digest(t.rounds()) && p.Requests == want && p.Queued == (t.Fault == compactQueue) && p.CommittedBeforeKill == (t.Fault == compactCommit) && p.TakenOver == (t.Fault == compactCrash || t.Fault == compactCommit) && p.ReplyLost == (t.Fault == compactReply)
}

func (s *suite) checkCompact() error {
	cases := s.fixedCases()
	if s.ConvergedAt == nil || len(s.Tasks) != len(cases) || len(s.Results) != len(cases) {
		return errors.New("incomplete compaction suite")
	}
	for i, r := range s.Results {
		if s.Profile == sseProfile && (r.Compact == nil || !r.Compact.Stream.valid()) {
			return errors.New("incomplete SSE evidence")
		}
		if s.chainProfile() != (s.Tasks[i].rounds() == 3) || r.Fault != cases[i] || !r.Compact.valid(s.Tasks[i]) {
			return fmt.Errorf("invalid checkpoint evidence %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) compactReport() string {
	if s.Profile != "compaction" && !s.chainProfile() {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## Compaction (simulated context overflow)\n\n|Case|Prior|Prefix|Through|Summary requests|Saves|Resumed requests|Public events (session/thread)|\n|---|---|---|---|---|---|---|---|\n")
	for _, r := range s.Results {
		if p := r.Compact; p != nil {
			fmt.Fprintf(&out, "|%s|%v|%d|%d|%d|%d|%d|%v|\n", r.Fault, p.Prior, p.Prefix, p.Through, p.Requests, p.Saves, p.Resumed, p.Events)
		}
	}
	if s.Profile == sseProfile && len(s.Results) == 1 && s.Results[0].Compact != nil && s.Results[0].Compact.Stream != nil {
		p := s.Results[0].Compact.Stream
		fmt.Fprintf(&out, "\nSSE recovery · API %d → %d · checkpoint observed %d ms after worker exit · live %d · before disconnect %d · replay %d · subsequent live %d · client replay %d · live after client replay %d\n", p.FromPID, p.ToPID, p.CatchUpMS, p.Live, p.Before, p.Replay, p.After, p.ClientReplay, p.ClientAfter)
	}
	return out.String()
}
