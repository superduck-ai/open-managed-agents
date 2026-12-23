package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

const (
	perfMatrixProfile   = "perf-matrix"
	perfStepRPS         = "step-rps"
	perfPGRTT2MS        = "pg-rtt-2ms"
	perfPGRTT5MS        = "pg-rtt-5ms"
	perfToolBatch       = "tool-batch"
	perfMultiAgent      = "multi-agent"
	perfToolBatchFault  = "perf-tool-batch"
	perfMultiAgentFault = "perf-multi-agent"
	perfMaxRate         = 500
)

type perfToolState struct {
	batchSize     int
	toolDelayMS   int
	model1DoneAt  atomic.Int64
	model2StartAt atomic.Int64
	toolCallsDone atomic.Int32
}

type perfMultiState struct {
	children        int
	childDelayMS    int
	parentFirstDone atomic.Int64
	parentResumeAt  atomic.Int64
	childStarts     sync.Map
	childEnds       sync.Map
}

type perfToolResult struct {
	BatchSize        int     `json:"batch_size"`
	Trial            int     `json:"trial"`
	TotalMS          float64 `json:"total_ms"`
	FirstModelMS     float64 `json:"first_model_ms"`
	ToolPhaseMS      float64 `json:"tool_phase_ms"`
	SecondModelMS    float64 `json:"second_model_ms"`
	ToolCallsDone    int32   `json:"tool_calls_done"`
	ModelCommitsSeen int     `json:"model_commits_seen"`
}

type perfMultiResult struct {
	Mode             string    `json:"mode"`
	Sessions         int       `json:"sessions"`
	ThreadsPerSess   int       `json:"threads_per_session"`
	WallMS           float64   `json:"wall_ms"`
	SessionWallMS    []float64 `json:"session_wall_ms"`
	ChildCommitMS    []float64 `json:"child_commit_ms"`
	ChildSetupMS     []float64 `json:"child_setup_ms"`
	ChildTTFTMS      []float64 `json:"child_ttft_ms"`
	ParentCommitMS   []float64 `json:"parent_commit_ms"`
	ModelCommitsSeen int       `json:"model_commits_seen"`
}

func perfPGRTTPolicy(strategy string) (int, int, bool) {
	switch strategy {
	case perfPGRTT2MS:
		return 1, 1, true
	case perfPGRTT5MS:
		return 2, 3, true
	default:
		return 0, 0, false
	}
}

func (s *suite) perfMatrixPlan() (*suite, error) {
	supported := []string{perfStepRPS, perfPGRTT2MS, perfPGRTT5MS, perfToolBatch, perfMultiAgent}
	if !slices.Contains(supported, s.Strategy) {
		return nil, fmt.Errorf("perf-matrix requires strategy in %v", supported)
	}
	if s.Strategy == perfToolBatch || s.Strategy == perfMultiAgent {
		return s, nil
	}
	if s.Rate < 1 || s.Rate > perfMaxRate {
		return nil, fmt.Errorf("perf-matrix %s requires --rps 1..%d", s.Strategy, perfMaxRate)
	}
	if s.Rounds < 1 || s.Rounds > 300 {
		return nil, errors.New("perf-matrix requires --rounds 1..300")
	}
	if s.Sessions == 0 {
		s.Sessions = 100
	}
	if s.Sessions < 1 || s.Sessions > 2000 {
		return nil, errors.New("perf-matrix requires --sessions 1..2000")
	}
	rng := rand.New(rand.NewPCG(s.Seed, 17))
	for range s.Sessions {
		p := task(fmt.Sprintf("%016x", rng.Uint64()), "baseline", s.Rounds)
		p.Locality = true
		s.Tasks = append(s.Tasks, p)
	}
	return s, nil
}

func (b *bench) runPerfMatrix(ctx context.Context, s *suite) error {
	switch s.Strategy {
	case perfStepRPS:
		return b.runLocality(ctx, s)
	case perfPGRTT2MS, perfPGRTT5MS:
		lo, hi, _ := perfPGRTTPolicy(s.Strategy)
		link := b.services["postgres"]
		if link == nil {
			return errors.New("postgres proxy not configured for pg-rtt")
		}
		rng := rand.New(rand.NewPCG(s.Seed, 99))
		link.setChaos(newChaosPolicy(rng, lo, hi, 0, false))
		defer link.clearChaos()
		return b.runLocality(ctx, s)
	case perfToolBatch:
		return b.runPerfToolBatch(ctx, s)
	case perfMultiAgent:
		return b.runPerfMultiAgent(ctx, s)
	default:
		return fmt.Errorf("unsupported perf-matrix strategy %s", s.Strategy)
	}
}

func (b *bench) runPerfToolBatch(ctx context.Context, s *suite) error {
	batchSizes := []int{1, 4, 16, 64}
	trialsPerSize := 3
	if s.Rounds > 0 && s.Rounds < 10 {
		trialsPerSize = s.Rounds
	}
	agent, vault := b.tools["always_allow"], b.vault
	for _, n := range batchSizes {
		for trialIdx := 1; trialIdx <= trialsPerSize; trialIdx++ {
			id := fmt.Sprintf("f0%02x%02x%04x", n, trialIdx, rand.Uint32()&0xffff)
			p := task(id, perfToolBatchFault, 1)
			t := newTrial(p)
			t.allowed.Store(true)
			st := &perfToolState{batchSize: n, toolDelayMS: 5}
			t.extra = st
			session, err := b.session(ctx, agent, vault)
			if err != nil {
				return err
			}
			b.sim.active.Store(session.UUID, t)
			b.sim.active.Store(t.ID, t)
			res, err := b.execPerfToolTrial(ctx, t, session, st, n, trialIdx)
			b.sim.active.Delete(session.UUID)
			b.sim.active.Delete(t.ID)
			if err != nil {
				return fmt.Errorf("tool-batch n=%d trial=%d: %w", n, trialIdx, err)
			}
			b.sim.log.add("perf_matrix", fmt.Sprintf("tool-%d-%d", n, trialIdx), res)
		}
	}
	return b.drain(ctx)
}

func (b *bench) waitSessionIdle(ctx context.Context, path string) error {
	return poll(ctx, 30*time.Second, func() (bool, error) {
		res, err := b.call(ctx, path+"/events?order=desc&limit=5", "", nil)
		if err != nil {
			return false, err
		}
		for _, e := range res.Data {
			if e.Type == "session.status_idle" {
				return true, nil
			}
		}
		return false, nil
	})
}

func (b *bench) execPerfToolTrial(ctx context.Context, t *trial, session db.Session, st *perfToolState, n, trialIdx int) (perfToolResult, error) {
	var commits []probe.Event
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case e := <-t.events:
				if e.Point == "model-commit" {
					mu.Lock()
					commits = append(commits, e)
					mu.Unlock()
				}
			case <-t.gate:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		t.release()
		<-done
	}()

	start := time.Now()
	if _, err := b.submit(ctx, "/v1/sessions/"+session.ExternalID, t.Inputs[0]); err != nil {
		return perfToolResult{}, err
	}
	if err := poll(ctx, 90*time.Second, func() (bool, error) {
		mu.Lock()
		c := len(commits)
		mu.Unlock()
		if c >= 2 {
			return true, nil
		}
		return false, nil
	}); err != nil {
		return perfToolResult{}, err
	}
	if err := b.waitSessionIdle(ctx, "/v1/sessions/"+session.ExternalID); err != nil {
		return perfToolResult{}, err
	}
	mu.Lock()
	c1, c2 := commits[0], commits[len(commits)-1]
	commitCount := len(commits)
	mu.Unlock()
	total := c2.At.Sub(start)
	m2Start := time.UnixMicro(st.model2StartAt.Load())
	firstModelMS := c1.At.Sub(start).Seconds() * 1000
	toolPhaseMS := m2Start.Sub(c1.At).Seconds() * 1000
	secondModelMS := c2.At.Sub(m2Start).Seconds() * 1000
	return perfToolResult{
		BatchSize:        n,
		Trial:            trialIdx,
		TotalMS:          total.Seconds() * 1000,
		FirstModelMS:     firstModelMS,
		ToolPhaseMS:      toolPhaseMS,
		SecondModelMS:    secondModelMS,
		ToolCallsDone:    st.toolCallsDone.Load(),
		ModelCommitsSeen: commitCount,
	}, nil
}

func (b *bench) runPerfMultiAgent(ctx context.Context, s *suite) error {
	parent, err := b.call(ctx, "/v1/agents", "", map[string]any{
		"name":  "PerfCoordinator",
		"model": map[string]string{"id": "bench/claude-sonnet-4-6"},
		"multiagent": map[string]any{
			"type": "multiagent_20261001",
			"subagents": map[string]any{
				"type":          "enabled",
				"inline_agents": map[string]string{"type": "enabled"},
			},
		},
	})
	if err != nil {
		return err
	}
	type modeSpec struct {
		name     string
		sessions int
		threads  int
	}
	modes := []modeSpec{
		{name: "1x1", sessions: 1, threads: 1},
		{name: "1x4", sessions: 1, threads: 4},
		{name: "1x16", sessions: 1, threads: 16},
		{name: "1x25", sessions: 1, threads: 25},
		{name: "25x1", sessions: 25, threads: 1},
	}
	for _, m := range modes {
		res, err := b.execPerfMultiMode(ctx, parent.ID, m.name, m.sessions, m.threads)
		if err != nil {
			return fmt.Errorf("multi-agent %s: %w", m.name, err)
		}
		b.sim.log.add("perf_matrix", "multi-"+m.name, res)
		if err := b.sample(ctx, s, "multi-"+m.name); err != nil {
			return err
		}
	}
	return b.drain(ctx)
}

func (b *bench) execPerfMultiMode(ctx context.Context, agentID, mode string, numSessions, threads int) (perfMultiResult, error) {
	type sessItem struct {
		trial   *trial
		session db.Session
		state   *perfMultiState
		commits []probe.Event
		mu      sync.Mutex
		done    chan struct{}
		wallMS  float64
	}
	items := make([]*sessItem, numSessions)
	for i := range numSessions {
		id := fmt.Sprintf("e0%02x%02x%04x", numSessions, i, rand.Uint32()&0xffff)
		p := task(id, perfMultiAgentFault, 1)
		t := newTrial(p)
		st := &perfMultiState{children: threads, childDelayMS: 250}
		t.extra = st
		sess, err := b.session(ctx, agentID, "")
		if err != nil {
			return perfMultiResult{}, err
		}
		it := &sessItem{trial: t, session: sess, state: st, done: make(chan struct{})}
		items[i] = it
		b.sim.active.Store(sess.UUID, t)
		b.sim.active.Store(t.ID, t)
		go func(item *sessItem) {
			defer close(item.done)
			for {
				select {
				case e := <-item.trial.events:
					if e.Point == "model-commit" {
						item.mu.Lock()
						item.commits = append(item.commits, e)
						item.mu.Unlock()
					}
				case <-item.trial.gate:
					return
				case <-ctx.Done():
					return
				}
			}
		}(it)
	}
	defer func() {
		for _, it := range items {
			it.trial.release()
			<-it.done
			b.sim.active.Delete(it.session.UUID)
			b.sim.active.Delete(it.trial.ID)
		}
	}()

	start := time.Now()
	group, gctx := errgroup.WithContext(ctx)
	for _, it := range items {
		item := it
		group.Go(func() error {
			t0 := time.Now()
			if _, err := b.submit(gctx, "/v1/sessions/"+item.session.ExternalID, item.trial.Inputs[0]); err != nil {
				return err
			}
			wantCommits := 2 + threads
			if err := poll(gctx, 120*time.Second, func() (bool, error) {
				item.mu.Lock()
				c := len(item.commits)
				item.mu.Unlock()
				return c >= wantCommits, nil
			}); err != nil {
				return err
			}
			if err := b.waitSessionIdle(gctx, "/v1/sessions/"+item.session.ExternalID); err != nil {
				return err
			}
			item.mu.Lock()
			endAt := time.Now()
			if len(item.commits) > 0 {
				endAt = item.commits[len(item.commits)-1].At
			}
			item.mu.Unlock()
			item.wallMS = endAt.Sub(t0).Seconds() * 1000
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return perfMultiResult{}, err
	}
	wallMS := 0.0
	for _, it := range items {
		it.mu.Lock()
		if len(it.commits) > 0 {
			if d := it.commits[len(it.commits)-1].At.Sub(start).Seconds() * 1000; d > wallMS {
				wallMS = d
			}
		}
		it.mu.Unlock()
	}
	res := perfMultiResult{
		Mode:           mode,
		Sessions:       numSessions,
		ThreadsPerSess: threads,
		WallMS:         wallMS,
	}
	for _, it := range items {
		res.SessionWallMS = append(res.SessionWallMS, it.wallMS)
		it.mu.Lock()
		res.ModelCommitsSeen += len(it.commits)
		for _, c := range it.commits {
			durMS := 0.0
			if c.CommitStart != nil {
				durMS = c.At.Sub(*c.CommitStart).Seconds() * 1000
			}
			isRoot := c.Lease.Ref.ThreadUUID == "" || c.Lease.Ref.ThreadUUID == c.Lease.Ref.SessionUUID
			if isRoot {
				res.ParentCommitMS = append(res.ParentCommitMS, durMS)
			} else {
				res.ChildCommitMS = append(res.ChildCommitMS, durMS)
				if c.Setup != nil && len(c.Setup.Points) > 1 {
					first := c.Setup.Points[0].AtUS
					last := c.Setup.Points[len(c.Setup.Points)-1].AtUS
					res.ChildSetupMS = append(res.ChildSetupMS, float64(last-first)/1000.0)
					if c.Setup.FirstTextUS > first {
						res.ChildTTFTMS = append(res.ChildTTFTMS, float64(c.Setup.FirstTextUS-first)/1000.0)
					}
				}
			}
		}
		it.mu.Unlock()
	}
	return res, nil
}

func (s *simulator) perfMatrixModel(w http.ResponseWriter, r *http.Request, t *trial, msgs []message) {
	switch t.Fault {
	case perfToolBatchFault:
		s.perfToolBatchModel(w, r, t, msgs)
	case perfMultiAgentFault:
		s.perfMultiAgentModel(w, r, t, msgs)
	default:
		w.WriteHeader(400)
	}
}

func (s *simulator) perfToolBatchModel(w http.ResponseWriter, r *http.Request, t *trial, msgs []message) {
	st := t.extra.(*perfToolState)
	results := 0
	for _, m := range msgs {
		if len(m.Content) == 0 || m.Content[0] == '"' {
			continue
		}
		var parts []modelPart
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == "tool_result" {
				results++
			}
		}
	}
	send := func(kind string, payload map[string]any) {
		payload["type"] = kind
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_%d", t.ID, results), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	if results == 0 {
		for i := range st.batchSize {
			id := fmt.Sprintf("toolu_%s_%d", t.ID, i)
			args, _ := json.Marshal(operation{ID: fmt.Sprintf("%s-%d", t.ID, i)})
			send("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": id, "name": t.remoteTool(), "input": struct{}{}}})
			send("content_block_delta", map[string]any{"index": i, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(args)}})
			send("content_block_stop", map[string]any{"index": i})
		}
		send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "tool_use"}, "usage": map[string]int{"output_tokens": 5}})
		send("message_stop", map[string]any{})
		st.model1DoneAt.Store(time.Now().UnixMicro())
		return
	}
	st.model2StartAt.Store(time.Now().UnixMicro())
	if results != st.batchSize {
		s.log.fail(fmt.Errorf("perf-tool-batch %s expected %d tool results, got %d", t.ID, st.batchSize, results))
	}
	send("content_block_start", map[string]any{"index": 0, "content_block": block{Type: "text"}})
	send("content_block_delta", map[string]any{"index": 0, "delta": block{Type: "text_delta", Text: t.Expected[0]}})
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 5}})
	send("message_stop", map[string]any{})
}

func (s *simulator) perfMultiAgentModel(w http.ResponseWriter, r *http.Request, t *trial, msgs []message) {
	st := t.extra.(*perfMultiState)
	firstMsg := ""
	if len(msgs) > 0 {
		firstMsg = string(msgs[0].Content)
	}
	send := func(kind string, payload map[string]any) {
		payload["type"] = kind
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if strings.Contains(firstMsg, "CHILD-"+t.Inputs[0]+"-") {
		idx := "0"
		if pos := strings.Index(firstMsg, "CHILD-"+t.Inputs[0]+"-"); pos >= 0 {
			rest := firstMsg[pos+len("CHILD-"+t.Inputs[0]+"-"):]
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			if end > 0 {
				idx = rest[:end]
			}
		}
		st.childStarts.Store(idx, time.Now().UnixMicro())
		send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_c%s", t.ID, idx), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
		send("content_block_start", map[string]any{"index": 0, "content_block": block{Type: "text"}})
		send("content_block_delta", map[string]any{"index": 0, "delta": block{Type: "text_delta", Text: "RESULT-" + t.ID + "-" + idx}})
		timer := time.NewTimer(time.Duration(st.childDelayMS) * time.Millisecond)
		select {
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
		send("content_block_stop", map[string]any{"index": 0})
		send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 5}})
		send("message_stop", map[string]any{})
		st.childEnds.Store(idx, time.Now().UnixMicro())
		return
	}

	raw, _ := json.Marshal(msgs)
	text := string(raw)
	if strings.Contains(text, "tool_result") {
		st.parentResumeAt.Store(time.Now().UnixMicro())
		send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_done", t.ID), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
		send("content_block_start", map[string]any{"index": 0, "content_block": block{Type: "text"}})
		send("content_block_delta", map[string]any{"index": 0, "delta": block{Type: "text_delta", Text: t.Expected[0]}})
		send("content_block_stop", map[string]any{"index": 0})
		send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 5}})
		send("message_stop", map[string]any{})
		return
	}

	send("message_start", map[string]any{"message": map[string]any{"id": fmt.Sprintf("msg_%s_fanout", t.ID), "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []block{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	for i := range st.children {
		id := fmt.Sprintf("toolu_%s_%d", t.ID, i)
		args, _ := json.Marshal(map[string]string{
			"description": "Child-" + strconv.Itoa(i),
			"prompt":      fmt.Sprintf("CHILD-%s-%d", t.Inputs[0], i),
		})
		send("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": id, "name": "subagent", "input": struct{}{}}})
		send("content_block_delta", map[string]any{"index": i, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(args)}})
		send("content_block_stop", map[string]any{"index": i})
	}
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": "tool_use"}, "usage": map[string]int{"output_tokens": 5}})
	send("message_stop", map[string]any{})
	st.parentFirstDone.Store(time.Now().UnixMicro())
}
