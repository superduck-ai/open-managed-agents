package cloudharness

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

type modelFunc func(context.Context, []Message) (ModelCompleted, error)

func (f modelFunc) Complete(ctx context.Context, history []Message) (ModelCompleted, error) {
	return f(ctx, history)
}

type toolFunc func(context.Context, ToolCall) ToolResult

func (f toolFunc) Execute(ctx context.Context, call ToolCall) ToolResult {
	return f(ctx, call)
}

type senderFunc func(context.Context, InputMessage, string) error

func (f senderFunc) SendToInputQueue(ctx context.Context, message InputMessage, dedupID string) error {
	return f(ctx, message, dedupID)
}

type observerFunc func(ThreadID, AgentEvent)

func (f observerFunc) OnEvent(threadID ThreadID, event AgentEvent) {
	f(threadID, event)
}

func TestRunModelStepStopsWhenCommitFails(t *testing.T) {
	commitErr := errors.New("lease revoked")
	continueCalled := false
	var committedContinue []InjectedMessage
	pipeline, err := NewExtensionBuilder().
		UseTurnStopping("verify", 10, func(context.Context, TurnStoppingInput) (TurnStoppingDecision, error) {
			return TurnStoppingDecision{
				ContinueMessages: []InjectedMessage{{ID: "cont-1", Message: UserMessage{Text: "keep going"}}},
			}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID:    "thread",
		ModelPolicy: ModelWork{AutoExecuteTools: true},
		History:     []Message{UserMessage{Text: "hi"}},
	}, ModelStepHooks{
		Attempt: func(context.Context, ModelRequest) (ModelAttemptResult, error) {
			return ModelAttemptResult{Completed: ModelCompleted{Message: AssistantMessage{Text: "done"}}}, nil
		},
		Commit: func(_ context.Context, commit ModelStepCommit) error {
			committedContinue = commit.ContinueMessages
			return commitErr
		},
		OnContinue: func(context.Context, []InjectedMessage) error {
			continueCalled = true
			return nil
		},
	})
	if !errors.Is(err, commitErr) || continueCalled || len(committedContinue) != 1 || committedContinue[0].ID != "cont-1" {
		t.Fatalf("err=%v continueCalled=%t committedContinue=%+v, want commitErr, continueCalled=false, and [cont-1]", err, continueCalled, committedContinue)
	}
}

func TestRunModelStepDeduplicatesInjectedMessagesAndRoutesTransitions(t *testing.T) {
	call := ToolCall{ID: "call-1", Name: "read", Arguments: "{}"}
	var execution []string
	var projectedCount int
	pipeline, err := NewExtensionBuilder().
		UsePreStep("inject", 10, func(ctx context.Context, req PreStepRequest, next PreStepNext) (PreStepDecision, error) {
			decision, err := next(ctx, req)
			if err != nil {
				return decision, err
			}
			decision.InjectedMessages = append(decision.InjectedMessages,
				InjectedMessage{ID: "already-persisted", Message: UserMessage{Text: "skip"}},
				InjectedMessage{ID: "fresh-1", Message: UserMessage{Text: "keep"}},
				InjectedMessage{ID: "fresh-1", Message: UserMessage{Text: "dup-in-step"}},
			)
			return decision, nil
		}).
		UseHistoryProjector("count", 10, func(_ context.Context, _ HistoryProjectionInput, history []Message) ([]Message, error) {
			projectedCount = len(history)
			return history, nil
		}).
		UseTurnStopping("check", 10, func(context.Context, TurnStoppingInput) (TurnStoppingDecision, error) {
			execution = append(execution, "turn-stopping")
			return TurnStoppingDecision{}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID:    "thread",
		ModelPolicy: ModelWork{AutoExecuteTools: true},
		History:     []Message{UserMessage{Text: "read file"}},
	}, ModelStepHooks{
		HasMessageID: func(_ context.Context, id string) (bool, error) {
			return id == "already-persisted", nil
		},
		OnModelStart: func(context.Context) error {
			execution = append(execution, "start")
			return nil
		},
		Attempt: func(_ context.Context, req ModelRequest) (ModelAttemptResult, error) {
			execution = append(execution, "attempt")
			if len(req.History) != 2 {
				t.Errorf("attempt history len = %d, want 2", len(req.History))
			}
			return ModelAttemptResult{Completed: ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{call}}}}, nil
		},
		Commit: func(_ context.Context, commit ModelStepCommit) error {
			execution = append(execution, "commit")
			if len(commit.Injected) != 1 || commit.Injected[0].ID != "fresh-1" {
				t.Errorf("committed injected = %+v, want [fresh-1]", commit.Injected)
			}
			if !reflect.DeepEqual(commit.Transition.Pending, ToolWork{Calls: []ToolCall{call}}) {
				t.Errorf("pending = %#v", commit.Transition.Pending)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if projectedCount != 2 || !slices.Equal(execution, []string{"start", "attempt", "commit"}) {
		t.Fatalf("projected=%d execution=%v, want 2 and [start attempt commit]", projectedCount, execution)
	}
	if !reflect.DeepEqual(outcome.Transition.Pending, ToolWork{Calls: []ToolCall{call}}) {
		t.Fatalf("outcome pending = %#v", outcome.Transition.Pending)
	}
}

func TestRunModelStepRejectsBeforeModelStart(t *testing.T) {
	started := false
	pipeline, err := NewExtensionBuilder().
		UsePreStep("reject", 10, func(context.Context, PreStepRequest, PreStepNext) (PreStepDecision, error) {
			return PreStepDecision{Reject: true, RejectReason: "blocked"}, nil
		}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = pipeline.RunModelStep(t.Context(), ModelStepInput{
		ThreadID: "thread",
		History:  []Message{UserMessage{Text: "hi"}},
	}, ModelStepHooks{
		OnModelStart: func(context.Context) error {
			started = true
			return nil
		},
		Attempt: func(context.Context, ModelRequest) (ModelAttemptResult, error) {
			started = true
			return ModelAttemptResult{}, nil
		},
	})
	if !errors.Is(err, ErrStepRejected) || started {
		t.Fatalf("err=%v started=%t, want ErrStepRejected and started=false", err, started)
	}
}

func TestAgentSystemReemitsPendingApprovalWhenResumed(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	call := ToolCall{ID: "call", Name: "add"}
	if err := store.AppendMessages(ctx, "thread", []MessageWithID{
		{ID: "input", Message: UserMessage{Text: "original"}},
		{ID: "call", Message: AssistantMessage{Calls: []ToolCall{call}}},
	}); err != nil {
		t.Fatal(err)
	}
	store.setPending("thread", ApprovalWork{Calls: []ToolCall{call}, ApprovalIDs: []ToolCallID{call.ID}})
	want := []AgentEvent{{Kind: ToolApprovalRequested, Call: call}}
	for _, input := range []StepInput{
		inputFor("thread", "input", UserMessage{Text: "replayed"}),
		inputFor("thread", "stale-approval", Approval{CallID: "stale", Granted: true}),
		inputFor("thread", "", ResumeThread{}),
	} {
		var events []AgentEvent
		observer := observerFunc(func(_ ThreadID, event AgentEvent) { events = append(events, event) })
		system := NewAgentSystem(store, nil, nil, nil)
		if _, err := system.Step(ctx, []StepInput{input}, observer, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(events, want) {
			t.Fatalf("input %T produced events %#v, want %#v", input.Message.Content, events, want)
		}
	}
}

func TestAgentSystemRetriesToolDeliveryWithoutExecutingAgain(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	queue := &MemoryInputQueue{}
	queueError := errors.New("queue unavailable")
	failingSender := senderFunc(func(context.Context, InputMessage, string) error { return queueError })
	var executions int
	tool := toolFunc(func(_ context.Context, call ToolCall) ToolResult {
		executions++
		return ToolResult{CallID: call.ID, Text: "42"}
	})
	call := ToolCall{ID: "call", Name: "add", Arguments: "{}"}
	model := modelFunc(func(_ context.Context, history []Message) (ModelCompleted, error) {
		if len(history) == 1 {
			return ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{call}}}, nil
		}
		want := []Message{UserMessage{Text: "calculate"}, AssistantMessage{Calls: []ToolCall{call}}, ToolResult{CallID: call.ID, Text: "42"}}
		if !reflect.DeepEqual(history, want) {
			return ModelCompleted{}, errors.New("model received unexpected history")
		}
		return ModelCompleted{Message: AssistantMessage{Text: "42"}}, nil
	})

	system := NewAgentSystem(store, model, tool, failingSender)
	if _, err := system.Step(ctx, []StepInput{inputFor("thread", "user", UserMessage{Text: "calculate"})}, nil, nil); err != nil {
		t.Fatal(err)
	}
	approval := []StepInput{inputFor("thread", "approval", Approval{CallID: call.ID, Granted: true})}
	if _, err := system.Step(ctx, approval, nil, nil); !errors.Is(err, queueError) {
		t.Fatalf("got %v, want queue error", err)
	}

	replacement := NewAgentSystem(store, model, tool, queue)
	outcome, err := replacement.Step(ctx, approval, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome[0].Outcome.(Skipped); !ok || executions != 1 {
		t.Fatalf("retry outcome=%#v tool executions=%d", outcome, executions)
	}
	err = queue.DeliverPending(ctx, 1, func(ctx context.Context, inputs []StepInput) error {
		completed, err := replacement.Step(ctx, inputs, nil, nil)
		if err == nil {
			outcome = completed
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome[0].Outcome.(Completed); !ok {
		t.Fatalf("tool result outcome=%#v, want Completed", outcome)
	}
}

func TestAgentSystemRunsMultipleToolsAndWaitsForAllResults(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	queue := &MemoryInputQueue{}
	first := ToolCall{ID: "call-1", Name: "read", Arguments: `{"file":"a"}`}
	second := ToolCall{ID: "call-2", Name: "read", Arguments: `{"file":"b"}`}
	var executed []ToolCallID
	tools := toolFunc(func(_ context.Context, call ToolCall) ToolResult {
		executed = append(executed, call.ID)
		return ToolResult{CallID: call.ID, Text: "contents:" + string(call.ID)}
	})
	model := modelFunc(func(_ context.Context, history []Message) (ModelCompleted, error) {
		if len(history) == 1 {
			return ModelCompleted{Message: AssistantMessage{Calls: []ToolCall{first, second}}}, nil
		}
		want := []Message{
			UserMessage{Text: "read both"},
			AssistantMessage{Calls: []ToolCall{first, second}},
			ToolResult{CallID: first.ID, Text: "contents:call-1"},
			ToolResult{CallID: second.ID, Text: "contents:call-2"},
		}
		if !reflect.DeepEqual(history, want) {
			return ModelCompleted{}, errors.New("model did not receive ordered multi-tool results")
		}
		return ModelCompleted{Message: AssistantMessage{Text: "done"}}, nil
	})
	system := NewAgentSystem(store, model, tools, queue)
	if _, err := system.Step(ctx, []StepInput{inputFor("thread", "user", UserMessage{Text: "read both"})}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := system.Step(ctx, []StepInput{inputFor("thread", "approve-1", Approval{CallID: first.ID, Granted: true})}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(executed) != 0 {
		t.Fatalf("executed before second approval: %v", executed)
	}
	if _, err := system.Step(ctx, []StepInput{inputFor("thread", "approve-2", Approval{CallID: second.ID, Granted: true})}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(executed, []ToolCallID{first.ID, second.ID}) {
		t.Fatalf("executed tools = %v", executed)
	}
	var queued []StepInput
	if err := queue.DeliverPending(ctx, 1, func(_ context.Context, inputs []StepInput) error {
		queued = append(queued, inputs...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 2 {
		t.Fatalf("queued results = %#v, want 2", queued)
	}
	firstOutcome, err := system.Step(ctx, []StepInput{queued[1]}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := firstOutcome[0].Outcome.(Skipped); !ok {
		t.Fatalf("first result outcome = %#v, want Skipped", firstOutcome[0].Outcome)
	}
	secondOutcome, err := system.Step(ctx, []StepInput{queued[0]}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := secondOutcome[0].Outcome.(Completed); !ok {
		t.Fatalf("second result outcome = %#v, want Completed", secondOutcome[0].Outcome)
	}
	if len(executed) != 2 {
		t.Fatalf("tools executed again on partial result: %v", executed)
	}
}

func TestAgentSystemBatchesByThreadAndWaitsForOtherThreads(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := NewMemoryStore()
	modelError := errors.New("second thread model failed")
	started := make(chan struct{})
	var calls atomic.Int32
	model := modelFunc(func(ctx context.Context, history []Message) (ModelCompleted, error) {
		if calls.Add(1) == 2 {
			close(started)
		}
		select {
		case <-started:
		case <-ctx.Done():
			return ModelCompleted{}, ctx.Err()
		}
		if reflect.DeepEqual(history, []Message{UserMessage{Text: "error"}}) {
			return ModelCompleted{}, modelError
		}
		if !reflect.DeepEqual(history, []Message{UserMessage{Text: "first"}, UserMessage{Text: "last"}}) {
			return ModelCompleted{}, errors.New("thread inputs were not folded in arrival order")
		}
		return ModelCompleted{Message: AssistantMessage{Text: "done"}}, nil
	})
	system := NewAgentSystem(store, model, nil, nil)
	inputs := []StepInput{
		inputFor("first", "1", UserMessage{Text: "first"}),
		inputFor("second", "1", UserMessage{Text: "error"}),
		inputFor("first", "2", UserMessage{Text: "last"}),
	}
	if _, err := system.Step(ctx, inputs, nil, nil); !errors.Is(err, modelError) {
		t.Fatalf("got %v, want modelError", err)
	}
	history, err := store.LoadHistoryUpTo(ctx, "first", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || !reflect.DeepEqual(history[2], AssistantMessage{Text: "done"}) {
		t.Fatalf("other thread did not commit: %#v", history)
	}
}

func TestAgentSystemDefersSyntheticInputUntilApprovalSettles(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	queue := &MemoryDeferQueue{}
	call := ToolCall{ID: "call", Name: "add"}
	if err := store.AppendMessages(ctx, "thread", []MessageWithID{
		{ID: "prior-user", Message: UserMessage{Text: "original"}},
		{ID: "call", Message: AssistantMessage{Calls: []ToolCall{call}}},
	}); err != nil {
		t.Fatal(err)
	}
	store.setPending("thread", ApprovalWork{Calls: []ToolCall{call}, ApprovalIDs: []ToolCallID{call.ID}})
	modelError := errors.New("model unavailable with deferred input")
	attempts := 0
	model := modelFunc(func(_ context.Context, history []Message) (ModelCompleted, error) {
		if len(history) != 4 || !reflect.DeepEqual(history[3], UserMessage{Text: "deferred"}) {
			return ModelCompleted{}, errors.New("deferred input did not follow approval")
		}
		attempts++
		if attempts == 1 {
			return ModelCompleted{}, modelError
		}
		return ModelCompleted{Message: AssistantMessage{Text: "done"}}, nil
	})
	system := NewAgentSystem(store, model, nil, nil)
	synthetic := inputFor("thread", "event", UserMessage{Text: "deferred"})
	synthetic.Message.Synthetic = true
	outcome, err := system.Step(ctx, []StepInput{synthetic}, nil, queue)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome[0].Outcome.(Skipped); !ok {
		t.Fatalf("deferred input outcome=%#v, want Skipped", outcome)
	}
	replay := inputFor("thread", "prior-user", UserMessage{Text: "original"})
	outcome, err = system.Step(ctx, []StepInput{replay}, nil, queue)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome[0].Outcome.(Skipped); !ok {
		t.Fatalf("replayed user input released deferred work: %#v", outcome)
	}
	denial := inputFor("thread", "denial", Approval{CallID: call.ID})
	if _, err := system.Step(ctx, []StepInput{denial}, nil, queue); !errors.Is(err, modelError) {
		t.Fatalf("deferred completion error = %v, want %v", err, modelError)
	}
	outcome, err = system.Step(ctx, []StepInput{denial}, nil, queue)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome[0].Outcome.(Completed); !ok {
		t.Fatalf("settled input outcome=%#v, want Completed", outcome)
	}
}

func TestAgentSystemDeduplicatesInput(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	model := modelFunc(func(context.Context, []Message) (ModelCompleted, error) {
		return ModelCompleted{Message: AssistantMessage{Text: "hello"}}, nil
	})
	inputs := []StepInput{inputFor("thread", "input-id", UserMessage{Text: "hello"})}
	system := NewAgentSystem(store, model, nil, nil)
	if _, err := system.Step(ctx, inputs, nil, nil); err != nil {
		t.Fatal(err)
	}
	replacement := NewAgentSystem(store, nil, nil, nil)
	outcomes, err := replacement.Step(ctx, inputs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcomes[0].Outcome.(Skipped); !ok {
		t.Fatalf("replay = %#v, want Skipped", outcomes)
	}
}

func inputFor(threadID ThreadID, dedupID string, input Input) StepInput {
	return StepInput{Message: InputMessage{GroupID: threadID, Content: input}, DedupID: dedupID}
}

func TestAgentSystemAppendsInputAndOutputOnlyAfterModelSucceeds(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	modelError := errors.New("model unavailable")
	user := UserMessage{Text: "read"}
	answer := AssistantMessage{Text: "done"}
	input := []StepInput{inputFor("thread", "input", user)}
	failingModel := modelFunc(func(context.Context, []Message) (ModelCompleted, error) {
		return ModelCompleted{}, modelError
	})
	system := NewAgentSystem(store, failingModel, nil, nil)
	if _, err := system.Step(ctx, input, nil, nil); !errors.Is(err, modelError) {
		t.Fatalf("failed completion = %v, want %v", err, modelError)
	}
	history, err := store.LoadHistoryUpTo(ctx, "thread", nil, nil)
	if err != nil || len(history) != 0 {
		t.Fatalf("failed completion stored history: %+v, %v", history, err)
	}

	model := modelFunc(func(_ context.Context, history []Message) (ModelCompleted, error) {
		if !reflect.DeepEqual(history, []Message{user}) {
			return ModelCompleted{}, errors.New("retried model must see the input exactly once")
		}
		return ModelCompleted{Message: answer}, nil
	})
	replacement := NewAgentSystem(store, model, nil, nil)
	if _, err := replacement.Step(ctx, input, nil, nil); err != nil {
		t.Fatal(err)
	}
	history, err = store.LoadHistoryUpTo(ctx, "thread", nil, nil)
	if err != nil || !reflect.DeepEqual(history, []Message{user, answer}) {
		t.Fatalf("committed history = %+v, %v", history, err)
	}
}

func TestAgentSystemStoresInputMetadataOnRoot(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	if err := store.EnsureRootThread(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	childID, err := store.SpawnThread(ctx, "root", "spawn")
	if err != nil {
		t.Fatal(err)
	}
	model := modelFunc(func(context.Context, []Message) (ModelCompleted, error) {
		return ModelCompleted{Message: AssistantMessage{Text: "ok"}}, nil
	})
	input := inputFor(childID, "input", UserMessage{Text: "hello"})
	input.Message.Metadata = []byte(`{"event":9007199254740993}`)
	system := NewAgentSystem(store, model, nil, nil)
	if _, err := system.Step(ctx, []StepInput{input}, nil, nil); err != nil {
		t.Fatal(err)
	}
	root, err := store.GetMetadata(ctx, "root")
	if err != nil || string(root) != string(input.Message.Metadata) {
		t.Fatalf("root metadata = %s, %v", root, err)
	}
	child, err := store.GetMetadata(ctx, childID)
	if err != nil || len(child) != 0 {
		t.Fatalf("child metadata = %s, %v", child, err)
	}
}
