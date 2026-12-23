package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

type plan struct {
	Locality  bool     `json:"locality,omitempty"`
	CrashLoad bool     `json:"-"`
	Traffic   bool     `json:"-"`
	ID        string   `json:"ID"`
	Fault     string   `json:"Fault"`
	Turns     int      `json:"Turns"`
	Inputs    []string `json:"Inputs"`
	Expected  []string `json:"Expected"`
}

func task(id, fault string, turns int) plan {
	p := plan{ID: id, Fault: fault, Turns: turns}
	for i := 1; i <= turns; i++ {
		p.Inputs = append(p.Inputs, fmt.Sprintf("BENCH-%s-%d", id, i))
		digest := sha256.Sum256([]byte(strings.Join(p.Inputs, "/")))
		p.Expected = append(p.Expected, fmt.Sprintf("OK-%x", digest[:8]))
	}
	return p
}

type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

var marker = regexp.MustCompile(`BENCH-([a-f0-9]+)-([1-9][0-9]*)|OK-[a-f0-9]{16}`)

func derive(messages []message) (string, string, error) {
	var id, answer string
	history := sha256.New()
	turns := 0
	want := "user"
	for _, m := range messages {
		var parts []block
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			var text string
			if err = json.Unmarshal(m.Content, &text); err != nil {
				return "", "", err
			}
			parts = []block{{Text: text}}
		}
		for _, part := range parts {
			if m.Role == "assistant" && (part.Text != answer || answer == "") {
				return id, "", errors.New("unexpected assistant content")
			}
			for _, match := range marker.FindAllStringSubmatch(part.Text, -1) {
				if m.Role != want {
					return id, "", errors.New("role order mismatch")
				}
				if want == "assistant" {
					if match[0] != answer {
						return id, "", errors.New("previous reply mismatch")
					}
					want = "user"
					continue
				}
				if turns == 0 {
					id = match[1]
				} else {
					history.Write([]byte("/"))
				}
				turns++
				if match[0] != fmt.Sprintf("BENCH-%s-%d", id, turns) {
					return id, "", errors.New("out of order input")
				}
				history.Write([]byte(match[0]))
				answer = fmt.Sprintf("OK-%x", history.Sum(nil)[:8])
				want = "assistant"
			}
		}
	}
	if want != "assistant" || id == "" {
		return id, "", errors.New("missing user input")
	}
	return id, answer, nil
}

type trial struct {
	withheld        string
	finalEpoch      int64
	writer          *commitWriter
	longCompact     *longCompactState
	extra           any
	lastInputTokens atomic.Int64
	longBarrier     bool
	pauseDirect     atomic.Bool
	compact         *compactProof
	compactSaved    atomic.Int32
	rollbackArms    atomic.Int32
	settlement      *settlementProof
	resumed         atomic.Int32
	batchProof      *batchProof
	sandbox         *sandboxProof
	toolLoss        *toolLossProof
	timeline
	plan
	events       chan probe.Event
	queued       chan struct{}
	gate         chan struct{}
	release      func()
	started      time.Time
	attempts     atomic.Int32
	allowed      atomic.Bool
	redeliveries int
	arrivals     chan lookupRequest
	parallel     *parallelProof
	canaries     []int64
	replacements []replacement
	crashes      []crashStep
	fenceGate    chan struct{}
	infra        *infraProof
	partition    *partitionProof
}

func newTrial(p plan) *trial {
	t := &trial{plan: p, events: make(chan probe.Event, max(128, p.Turns*16)), queued: make(chan struct{}), gate: make(chan struct{}), started: time.Now()}
	if slices.Contains(partitionCases, p.Fault) {
		t.fenceGate = make(chan struct{})
	}
	if p.Fault == "F10" {
		t.arrivals = make(chan lookupRequest, 2)
	}
	t.release = sync.OnceFunc(func() { close(t.gate) })
	return t
}

type simulator struct {
	strategy       string
	swept          atomic.Uint64
	inputReady     chan chan struct{}
	holdCommit     chan string
	killed         sync.Map
	active         sync.Map
	log            *ledger
	effects        effectStore
	kvCache        kvCacheTracker
	chaosBurst     atomic.Bool
	chaosBurstHits atomic.Int64
}

func (t *trial) barrier(ctx context.Context) bool {
	select {
	case <-t.gate:
		return true
	case <-ctx.Done():
		return false
	case <-time.After(190 * time.Second):
		return false
	}
}

func (s *simulator) receiveProbe(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	var e probe.Event
	if dec.Decode(&e) != nil {
		w.WriteHeader(400)
		return
	}
	if e.Point == "expired-sweep" {
		s.swept.Add(e.Delivery)
		s.log.add("faults", s.strategy, e)
		return
	}
	if v, ok := s.active.Load(e.Lease.Ref.SessionUUID); ok {
		t := v.(*trial)
		if t.CrashLoad && e.Point == "model-commit" {
			select {
			case s.holdCommit <- t.ID:
				s.log.add("faults", t.ID, "commit notification withheld")
				<-r.Context().Done()
				return
			default:
			}
		}
		s.log.add("observations", t.ID, e)
		t.observe(e)
		if t.dropReply(e.Point) {
			w.WriteHeader(http.StatusAccepted)
		}
		if t.acceptedBarrier(r.Context(), e) {
			return
		}
		if (drainCase(t.Fault) || t.Fault == "rolling") && e.Point == "released" {
			t.release()
		}
		pause := e.Point == "claim" && e.Route == "direct" && t.pauseDirect.CompareAndSwap(true, false)
		if !t.Traffic || e.Point == "model-commit" || t.infra != nil && outageCompletion(e) {
			t.events <- e
		}
		if pause || e.Point == "model-commit" && t.Fault == hookGap || e.Point == "compact-saved" && t.Fault == compactCommit && t.compactSaved.Load() == int32(t.rounds()) {
			<-r.Context().Done()
			return
		}
		if e.Point == "F07" && t.Fault == "F11-completed" || e.Point == t.Fault || e.Point == "claim" && t.Fault == "F03" {
			t.barrier(r.Context())
		}
	}
}

func (s *simulator) dispatchSpecialModel(w http.ResponseWriter, r *http.Request, t *trial, rawBody []byte, reqMessages []message, toolNames []string) bool {
	if t == nil {
		return false
	}
	switch {
	case strings.HasPrefix(t.Fault, "perf-"):
		s.perfMatrixModel(w, r, t, reqMessages)
		return true
	case t.Fault == chaosLoadItemFault:
		return s.maybeInjectChaosBurst(w, t)
	case t.providerChaosCase():
		s.handleProviderChaos(w, r, t, reqMessages)
		return true
	case t.realSandboxCase():
		s.realSandboxModel(w, r, t, reqMessages)
		return true
	case t.longCompactionCase():
		s.longCompactionModel(w, r, t, rawBody, reqMessages)
		return true
	case t.compactCase():
		s.compactModel(w, r, t, reqMessages)
		return true
	case s.longModel(w, r, t, reqMessages):
		return true
	case t.isSandbox():
		s.sandboxModel(w, t, reqMessages)
		return true
	case isTool(t.Fault):
		s.toolModel(w, t, reqMessages, slices.Contains(toolNames, t.remoteTool()))
		return true
	default:
		return s.modelFault(w, r, t, reqMessages)
	}
}

func (s *simulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/sandboxes/bench-") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"sandboxID":%q,"envdURL":"http://127.0.0.1:1"}`, strings.Split(r.URL.Path, "/")[2])
		return
	}
	if strings.HasPrefix(r.URL.Path, "/fence/") {
		s.fenceRequest(w, r)
		return
	}
	if r.URL.Path == "/mcp" {
		s.mcp(w, r)
		return
	}
	if r.URL.Path == "/probe" {
		s.receiveProbe(w, r)
		return
	}
	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		w.WriteHeader(400)
		return
	}
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []message `json:"messages"`
	}
	if json.Unmarshal(rawBody, &req) != nil {
		w.WriteHeader(400)
		return
	}
	matchedTrial := s.modelTrial(req.Messages)
	if matchedTrial == nil {
		matchedTrial = s.longCompactTrial(req.Messages)
	}
	if matchedTrial != nil {
		s.kvCache.record(matchedTrial.ID, rawBody)
	}
	toolNames := make([]string, len(req.Tools))
	for i, tool := range req.Tools {
		toolNames[i] = tool.Name
	}
	if s.dispatchSpecialModel(w, r, matchedTrial, rawBody, req.Messages, toolNames) {
		return
	}
	id, answer, err := derive(req.Messages)
	if matchedTrial != nil && matchedTrial.Fault == "F11" {
		id, answer, err = interruptedReply(matchedTrial.plan, req.Messages)
	}
	if matchedTrial == nil && id != "" {
		s.kvCache.record(id, rawBody)
	}
	v, ok := s.active.Load(id)
	if err != nil || !ok {
		s.log.fail(fmt.Errorf("invalid model history %q: %v", id, err))
		w.WriteHeader(400)
		return
	}
	t := v.(*trial)
	if t.settlement != nil {
		n := t.attempts.Add(1)
		if n > 4 {
			s.log.fail(fmt.Errorf("settlement model request limit exceeded for %s", id))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.log.add("observations", id, fmt.Sprintf("model-request-%d", n))
	} else if t.Locality || t.Fault == stormLoadProfile || t.Fault == stormProfile || t.Fault == stickyRecovery || slices.Contains(acceptedCases, t.Fault) || slices.Contains(lossCases, t.Fault) {
		t.attempts.Add(1)
	}
	if t.Locality || t.Fault == stormLoadProfile {
		t.observe(probe.Event{Point: "provider-in", At: time.Now()})
	}
	s.log.add("observations", id, answer)
	s.sendAnswer(w, r, t, id, answer)
}

func (t *trial) holdPartialAnswer() bool {
	return !t.Locality && !slices.Contains(acceptedCases, t.Fault) && t.Fault != stickyRecovery && t.Fault != oomSpikeFault && !t.realSandboxCase() && !t.providerChaosCase() && t.Fault != chaosLoadItemFault && !t.longCompactionCase() && t.Fault != longCompactLoadFault && !t.compactCase() && !strings.HasPrefix(t.Fault, "F12") && t.Fault != "F06" && t.Fault != "F11-completed"
}

func (s *simulator) sendAnswer(w http.ResponseWriter, r *http.Request, t *trial, id, answer string) {
	first := len(t.Expected) > 0 && answer == t.Expected[0]
	if directDrain(t.Fault) || t.Fault == apiFailoverProfile {
		first = len(t.Expected) > 1 && answer == t.Expected[1]
	}
	if first && t.Fault == "F04" {
		t.events <- probe.Event{Point: "F04"}
		if !t.barrier(r.Context()) {
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind, fields string) {
		fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", kind, kind, fields)
		w.(http.Flusher).Flush()
	}
	if t.settlement != nil {
		id = fmt.Sprintf("%s_%d", id, t.attempts.Load())
	}
	inputTokens := max(int64(10), t.lastInputTokens.Load())
	send("message_start", fmt.Sprintf(`"message":{"id":"msg_%s","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":%d,"output_tokens":0}}`, id, inputTokens))
	send("content_block_start", `"index":0,"content_block":{"type":"text","text":""}`)
	if s.maybeStreamOOMSpike(w, r, t) {
		return
	}
	s.deliverAnswerTail(w, r, t, answer, first, send)
}

func (s *simulator) deliverAnswerTail(w http.ResponseWriter, r *http.Request, t *trial, answer string, first bool, send func(string, string)) {
	delta := func(text string) {
		send("content_block_delta", `"index":0,"delta":{"type":"text_delta","text":"`+text+`"}`)
	}
	delta(answer[:7])
	if !t.waitModelDelay(r.Context()) {
		return
	}
	remaining := answer[7:]
	if first && repeatDrain(t.Fault) {
		if !s.repeatAttempt(r.Context(), t) {
			return
		}
	} else if t.longBarrier {
		t.events <- probe.Event{Point: "partial"}
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		if !streamPressure(r.Context(), t.gate, tick.C, remaining, delta) {
			return
		}
	} else if strings.HasPrefix(t.Fault, "failback") {
		if answer == t.Expected[3] {
			t.events <- probe.Event{Point: "load"}
			if !t.barrier(r.Context()) {
				return
			}
		}
	} else if first && t.holdPartialAnswer() {
		if !t.Traffic {
			t.events <- probe.Event{Point: "partial", At: time.Now()}
		}
		if t.Fault == "F07" {
			select {
			case <-t.queued:
			case <-r.Context().Done():
				return
			case <-t.gate:
				return
			}
		} else if !t.barrier(r.Context()) {
			return
		}
	}
	if !t.longBarrier {
		delta(remaining)
	}
	send("content_block_stop", `"index":0`)
	send("message_delta", `"delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}`)
	if t.Fault == "F06" {
		t.events <- probe.Event{Point: "F06"}
		if !t.barrier(r.Context()) {
			return
		}
	}
	send("message_stop", `"stop_sequence":null`)
}

func (s *simulator) maybeStreamOOMSpike(w http.ResponseWriter, r *http.Request, t *trial) bool {
	if t.Fault != oomSpikeFault || t.attempts.Add(1) != 1 {
		return false
	}
	s.streamOOMSpike(w, r)
	return true
}

func (s *simulator) streamOOMSpike(w http.ResponseWriter, r *http.Request) {
	chunk := strings.Repeat("O", 4096)
	flusher, _ := w.(http.Flusher)
	for range 40000 {
		if r.Context().Err() != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", chunk); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func (t *trial) waitModelDelay(ctx context.Context) bool {
	if !t.Locality && !t.Traffic && t.Fault != stormLoadProfile {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(loadModelDelay):
		if t.Fault == stormLoadProfile {
			t.observe(probe.Event{Point: "provider-out", At: time.Now()})
		}
		return true
	}
}
