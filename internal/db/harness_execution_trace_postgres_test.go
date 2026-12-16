//go:build integration

package db_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

const traceResult = `{"content":[{"type":"text","text":"executed"}]}`

func TestTraceHTTPProcess(t *testing.T) {
	if role := os.Getenv("OMA_TRACE_CHILD"); role != "tool" && role != "model" {
		return
	}
	input := json.NewDecoder(os.Stdin)
	fmt.Fprintln(os.Stdout, "ready")
	var endpoint string
	if err := input.Decode(&endpoint); err != nil {
		t.Fatal(err)
	}
	if endpoint == "finish" {
		return
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != traceResult {
		t.Fatal("invalid HTTP response")
	}
	fmt.Fprintln(os.Stdout, string(body))
	var end string
	if err = input.Decode(&end); err != nil || end != "finish" {
		t.Fatal("missing finish")
	}
}

type executionState struct {
	Conflict bool   `json:"conflict"`
	Audit    bool   `json:"audit"`
	OAuth    string `json:"oauth"`
	Call     string `json:"call"`
	Acked    bool   `json:"acked"`
	Worker   bool   `json:"worker"`
	Effects  int    `json:"effects"`
	InFlight bool   `json:"inFlight"`
	Reply    bool   `json:"reply"`
	Events   int    `json:"events"`
	Settled  int    `json:"settled"`
	Fault    bool   `json:"fault"`
}

type executionReplay struct {
	tool          string
	oauthReturned bool
	conflict      bool
	audit         []byte
	db.ToolExecutionFixture
	t                *testing.T
	broker           traceBroker
	requests, events jetstream.Stream
	consumer         jetstream.Consumer
	delivery         jetstream.Msg
	executor         *traceProcess
	endpoint         string
	applied          chan struct{}
	release          chan struct{}
	effects          atomic.Int32
	callID           string
	attempt          int
	reply            []byte
	fault            bool
	wake             *db.HarnessWake
	settlements      int
}

func TestHarnessTraceToolExecution(t *testing.T) {
	db.RunHarnessTraces(t, "toolExecution", func(t *testing.T, source, data []byte) error {
		r := executionReplay{t: t, fault: true}
		return harnesstrace.Replay("toolExecution", source, data, r.apply, r.observe)
	})
}

func (r *executionReplay) init() error {
	r.ToolExecutionFixture = db.NewToolExecutionFixture(r.t, r.tool)
	ctx := r.t.Context()
	var err error
	r.broker, err = newTraceBroker(r.t)
	if err != nil {
		return err
	}
	if r.requests, err = r.broker.js.Stream(ctx, harnessworker.ToolExecuteStreamName); err != nil {
		return err
	}
	if r.events, err = r.broker.js.Stream(ctx, harnessworker.ToolEventsStreamName); err != nil {
		return err
	}
	if r.consumer, err = r.events.Consumer(ctx, harnessworker.ToolEventsConsumerName); err != nil {
		return err
	}
	if err = r.broker.queue.PublishToolExecute(ctx, r.Item); err != nil {
		return err
	}
	if err = r.Store.MarkHarnessToolExecutionPublished(ctx, r.Item.Turn, r.Item.ToolUUID, r.Item.DispatchAttempt); err != nil {
		return err
	}
	r.applied = make(chan struct{}, 2)
	r.release = make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/"+r.Item.ToolUUID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.effects.Add(1)
		r.applied <- struct{}{}
		select {
		case <-req.Context().Done():
		case <-r.release:
			_, _ = io.WriteString(w, traceResult)
		}
	}))
	r.endpoint = server.URL + "/" + r.Item.ToolUUID
	r.t.Cleanup(server.Close)
	return nil
}

func (r *executionReplay) accept() error {
	ctx := r.t.Context()
	consumer, err := r.requests.Consumer(ctx, harnessworker.ToolExecuteSandboxConsumerName)
	if err != nil {
		return err
	}
	r.delivery, err = consumer.Next(jetstream.FetchMaxWait(2 * time.Second))
	if err != nil {
		return err
	}
	var msg struct {
		ToolUUID string `json:"tool_uuid"`
		TurnUUID string `json:"turn_uuid"`
		Attempt  int    `json:"dispatch_attempt"`
	}
	if err = json.Unmarshal(r.delivery.Data(), &msg); err != nil {
		return err
	}
	if msg.ToolUUID != r.Item.ToolUUID || msg.TurnUUID != r.Item.Turn.UUID || msg.Attempt != r.Item.DispatchAttempt {
		return errors.New("wrong execution identity")
	}
	submission := db.SandboxToolCallSubmission{Scope: r.Scope, Tool: r.tool, Input: r.Item.Arguments, QueueTimeout: time.Minute, Timeout: time.Minute,
		Validate: func(context.Context) (db.SandboxToolCallValidation, error) {
			if r.tool == "bash" {
				return db.SandboxToolCallValidation{}, nil
			}
			name := "memory_version"
			return db.SandboxToolCallValidation{Finalizer: &name, FinalizerState: []byte("{}"), FinalizeAfter: time.Minute}, nil
		}}
	dispatch, err := r.Store.DispatchHarnessSandboxToolCall(ctx, r.Item.Turn, msg.ToolUUID, msg.Attempt, submission)
	if err != nil || dispatch.Status != db.HarnessToolExecutionReady {
		return fmt.Errorf("dispatch %s: %v", dispatch.Status, err)
	}
	r.callID = dispatch.Call.UUID
	return nil
}

func (r *executionReplay) dispatch() error {
	calls, err := r.Store.ClaimSandboxToolCalls(r.t.Context(), r.Scope, 2)
	if err != nil || len(calls) != 1 || calls[0].UUID != r.callID || calls[0].Attempt != r.attempt+1 {
		return fmt.Errorf("unexpected claim for attempt %d: %v", r.attempt+1, err)
	}
	if r.attempt > 0 {
		if _, err = r.report("started", nil); !errors.Is(err, db.ErrToolCallConflict) {
			return fmt.Errorf("stale attempt started: %v", err)
		}
	}
	r.attempt = calls[0].Attempt
	r.executor, err = startTraceProcess(r.t, "TestTraceHTTPProcess", "tool")
	if err != nil {
		return err
	}
	return r.executor.expect("ready")
}

func (r *executionReplay) report(event string, result []byte) (db.SandboxToolCall, error) {
	report := db.SandboxToolCallReport{Scope: r.Scope, CallUUID: r.callID, Attempt: r.attempt, Event: event, Result: result}
	if event == "interrupted" {
		report.Reason = "stop_requested"
	}
	if result != nil {
		digest := fmt.Sprintf("%x", sha256.Sum256(result))
		size := int64(len(result))
		report.ResultBytes, report.ResultSHA256 = &size, &digest
	}
	return r.Store.ReportSandboxToolCall(r.t.Context(), report)
}

func (r *executionReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		r.tool = c.Args[0]
		return r.init()
	case "waitOAuth":
		_, err := r.report("oauth_wait", nil)
		return err
	case "lateResult":
		call, err := r.report("succeeded", []byte(traceResult))
		if err != nil {
			return err
		}
		if len(call.LateResult) == 0 {
			return errors.New("late result was not retained")
		}
		stored, err := r.read()
		if err != nil {
			return err
		}
		var body struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(stored.LateResult, &body) != nil || len(body.Content) != 1 || body.Content[0].Text != "executed" {
			return errors.New("unexpected late audit payload")
		}
		r.audit = bytes.Clone(stored.LateResult)
	case "conflictAudit":
		if _, err := r.report("failed", []byte(`{"content":[],"isError":true}`)); !errors.Is(err, db.ErrToolCallConflict) {
			return fmt.Errorf("conflicting late result accepted: %v", err)
		}
		r.conflict = true
	case "resumeOAuth":
		if _, err := r.report("oauth_resume", nil); !errors.Is(err, db.ErrToolCallConflict) {
			return fmt.Errorf("lost call accepted OAuth resume: %v", err)
		}
		r.oauthReturned = true
	case "accept":
		return r.accept()
	case "ack":
		inspected, err := r.Store.InspectHarnessToolExecution(ctx, r.Item.Turn, r.Item.ToolUUID, r.Item.DispatchAttempt)
		if err != nil || inspected.Status != db.HarnessToolExecutionIgnored {
			return fmt.Errorf("execution still dispatchable: %v", err)
		}
		return r.delivery.DoubleAck(ctx)
	case "dispatch":
		return r.dispatch()
	case "begin":
		_, err := r.report("started", nil)
		return err
	case "execute":
		if err := r.executor.in.Encode(r.endpoint); err != nil {
			return err
		}
		select {
		case <-r.applied:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("external effect not observed")
		}
	case "receive":
		close(r.release)
		if err := r.executor.expect(traceResult); err != nil {
			return err
		}
		r.reply = []byte(r.executor.out.Text())
	case "requestCancel":
		_, err := r.Store.CancelSandboxToolCall(ctx, r.Scope)
		return err
	case "crash", "stopped", "persist":
		return r.stop(c.Op)
	case "recover":
		return r.recoverCall()
	case "succeedCall", "failCall":
		var failure []byte
		if c.Op == "failCall" {
			failure = []byte(`{"isError":true,"content":[]}`)
		}
		call, err := r.read()
		if err != nil {
			return err
		}
		_, err = r.Store.FinalizeSandboxToolCall(ctx, call, failure)
		return err
	case "publish", "duplicate":
		return r.publish(c.Op == "duplicate")
	case "consume":
		return r.consume()
	default:
		return errors.New("unknown execution command")
	}
	return nil
}

func (r *executionReplay) stop(op string) error {
	switch op {
	case "crash":
		r.fault = false
	case "persist":
		if _, err := r.report("succeeded", r.reply); err != nil {
			return err
		}
	case "stopped":
		if _, err := r.report("interrupted", []byte(`{"content":[]}`)); err != nil {
			return err
		}
	}
	err := r.executor.stop(op == "crash" || op == "stopped" && r.effects.Load() > 0 && r.reply == nil)
	r.executor = nil
	r.reply = nil
	return err
}

func (r *executionReplay) recoverCall() error {
	r.Expire(r.callID)
	changed, err := r.Store.SweepSandboxToolCalls(r.t.Context())
	if err != nil || len(changed) != 1 || changed[0].UUID != r.callID {
		return fmt.Errorf("swept %d calls: %v", len(changed), err)
	}
	if changed[0].State == "lost" {
		calls, err := r.Store.ClaimSandboxToolCalls(r.t.Context(), r.Scope, 1)
		if err != nil || len(calls) != 0 {
			return fmt.Errorf("lost call reclaimed: %v", err)
		}
	}
	return nil
}

func (r *executionReplay) read() (db.SandboxToolCall, error) {
	return r.Store.GetSandboxToolCallByUUID(r.t.Context(), r.Scope.OrganizationUUID, r.Scope.WorkspaceUUID, r.callID)
}

func (r *executionReplay) publish(duplicate bool) error {
	if duplicate {
		if err := expireTraceIDs(r.t, r.broker.js, r.events, "oma.harness.tool_events.v1.probe.probe.probe.terminal"); err != nil {
			return err
		}
		r.fault = false
	}
	call, err := r.read()
	if err != nil {
		return err
	}
	event, ok, err := r.Store.ResolveHarnessToolEvent(r.t.Context(), call)
	if err != nil || !ok || event.ToolUUID != r.Item.ToolUUID || event.CallUUID != r.callID {
		return fmt.Errorf("terminal event identity: %v", err)
	}
	return r.broker.queue.PublishToolEvent(r.t.Context(), event)
}

func (r *executionReplay) consume() error {
	ctx := r.t.Context()
	message, err := r.consumer.Next(jetstream.FetchMaxWait(2 * time.Second))
	if err != nil {
		return err
	}
	var delivery struct {
		CallUUID string `json:"call_uuid"`
		ToolUUID string `json:"tool_uuid"`
		State    string `json:"state"`
		Attempt  int    `json:"attempt"`
	}
	if err = json.Unmarshal(message.Data(), &delivery); err != nil {
		return err
	}
	call, err := r.read()
	if err != nil {
		return err
	}
	if delivery.CallUUID != call.UUID || delivery.ToolUUID != r.Item.ToolUUID || delivery.State != call.State || delivery.Attempt != call.Attempt {
		return errors.New("terminal event mismatch")
	}
	event, ok, err := r.Store.ResolveHarnessToolEvent(ctx, call)
	if err != nil || !ok {
		return fmt.Errorf("resolve event: %v", err)
	}
	got, err := r.Store.InspectHarnessToolEvent(ctx, event)
	if err != nil {
		return err
	}
	switch got.Status {
	case db.HarnessToolEventReady:
		result := sessioncontract.HarnessToolResult{Text: call.State, Failed: call.State != "succeeded"}
		done, err := r.Store.SettleWaitingHarnessTool(ctx, r.SessionID, got.Turn, got.Tool.UUID, result, nil)
		if err != nil || done.Status != db.HarnessToolEventSettled || done.Wake == nil {
			return fmt.Errorf("settlement %s: %v", done.Status, err)
		}
		r.wake = done.Wake
		r.settlements++
	case db.HarnessToolEventNeedsWake:
		if got.Wake == nil || r.wake == nil || *got.Wake != *r.wake {
			return errors.New("duplicate changed wake")
		}
	default:
		return fmt.Errorf("unexpected terminal status %s", got.Status)
	}
	return message.DoubleAck(ctx)
}

func (r *executionReplay) observe() (executionState, error) {
	ctx := r.t.Context()
	s := executionState{OAuth: "none", Call: "queued", Worker: r.executor != nil, Effects: int(r.effects.Load()), Reply: r.reply != nil, Fault: r.fault}
	s.InFlight = s.Worker && s.Effects > 0 && !s.Reply
	requests, err := r.requests.Info(ctx)
	if err != nil {
		return s, err
	}
	if requests.State.Msgs > 1 {
		return s, errors.New("duplicate execution command")
	}
	s.Acked = requests.State.Msgs == 0
	events, err := r.events.Info(ctx)
	if err != nil {
		return s, err
	}
	s.Events = int(events.State.Msgs)
	tools, err := r.Store.ListHarnessTools(ctx, r.Item.Turn)
	if err != nil || len(tools) != 1 || tools[0].UUID != r.Item.ToolUUID {
		return s, fmt.Errorf("unexpected harness tool: %v", err)
	}
	tool := tools[0]
	if r.callID != "" {
		call, err := r.read()
		if err != nil {
			return s, err
		}
		if tool.SandboxCallUUID == nil || *tool.SandboxCallUUID != r.callID || call.Attempt != r.attempt {
			return s, errors.New("sandbox identity drift")
		}
		s.Call = call.State
		s.Audit = len(call.LateResult) > 0
		s.Conflict = r.conflict
		if !bytes.Equal(call.LateResult, r.audit) {
			return s, errors.New("late result changed")
		}
		if call.State == "lost" && len(call.Result) != 0 {
			return s, errors.New("late result became authoritative")
		}
		if call.OAuthWaitStartedAt != nil {
			s.OAuth = "waiting"
		}
		if r.oauthReturned {
			s.OAuth = "returned"
		}
	}
	if tool.Result != nil {
		if *tool.Result != s.Call || tool.Failed != (s.Call != "succeeded") {
			return s, errors.New("terminal result mismatch")
		}
		s.Settled = 1
	}
	if s.Settled != r.settlements {
		return s, errors.New("settlement count mismatch")
	}
	return s, nil
}
