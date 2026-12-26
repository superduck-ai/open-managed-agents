package db

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

func harnessRootKey(ref HarnessTurnRef) harnessThreadKey {
	return harnessThreadKey{Scope: ref.conversationScope(), UUID: ref.SessionUUID}
}

func (r harnessTurnRow) historyKey(scope HarnessTurnRef) harnessThreadKey {
	return harnessThreadKey{Scope: scope.conversationScope(), UUID: r.ThreadUUID}
}

func (r harnessTurnRow) historyInputID() string {
	return r.InputEventUUID
}

func (r harnessTurnRow) historyTurnUUID() string {
	return r.UUID
}

func (t HarnessTool) conversationCall() harness.ToolCall {
	return harness.ToolCall{ID: harness.ToolCallID(t.CallID), Name: t.Name, Arguments: string(t.Arguments)}
}

func harnessPendingCalls(completion HarnessModelCompletion) ([]harness.ToolCall, []harness.ToolCallID, error) {
	messageCalls := completion.Message.ToolCalls()
	switch pending := completion.Pending.(type) {
	case nil:
		if len(messageCalls) != 0 {
			return nil, nil, ErrInvalidState
		}
		return nil, nil, nil
	case harness.ToolWork:
		if len(pending.Calls) == 0 || !slices.Equal(pending.Calls, messageCalls) {
			return nil, nil, ErrInvalidState
		}
		return pending.Calls, nil, nil
	case harness.ApprovalWork:
		if len(pending.Calls) == 0 || !slices.Equal(pending.Calls, messageCalls) {
			return nil, nil, ErrInvalidState
		}
		approvalIDs := pending.ApprovalIDs
		if len(approvalIDs) == 0 {
			approvalIDs = make([]harness.ToolCallID, 0, len(pending.Calls))
			for _, call := range pending.Calls {
				approvalIDs = append(approvalIDs, call.ID)
			}
		}
		return pending.Calls, approvalIDs, nil
	case harness.UserChoiceWork:
		if len(pending.Calls) == 0 || !slices.Equal(pending.Calls, messageCalls) {
			return nil, nil, ErrInvalidState
		}
		return pending.Calls, pending.ApprovalIDs, nil
	default:
		return nil, nil, ErrInvalidState
	}
}

func recordHarnessModelHistory(ctx context.Context, executor yourbatis.Executor, scope HarnessTurnRef, turn harnessTurnRow, completion HarnessModelCompletion) ([]HarnessTool, error) {
	calls, approvalIDs, err := harnessPendingCalls(completion)
	if err != nil {
		return nil, err
	}
	seen := make(map[harness.ToolCallID]struct{}, len(calls))
	for _, call := range calls {
		if call.ID == "" || call.Name == "" {
			return nil, ErrInvalidState
		}
		if _, duplicate := seen[call.ID]; duplicate {
			return nil, ErrInvalidState
		}
		seen[call.ID] = struct{}{}
	}
	ref := turn.reference(scope)
	historyTurnUUID := turn.historyTurnUUID()
	key := turn.historyKey(scope)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return nil, err
	}
	inputs, err := harnessCompletionInputs(ctx, executor, ref, turn, completion.UserText, completion.UserBlocks)
	if err != nil {
		return nil, err
	}
	messageID := fmt.Sprintf("transition:%s:%d:0", key.UUID, state.Version+1)
	messages := make([]harness.MessageWithID, 0, len(inputs)+len(completion.InjectedMessages)+2)
	if completion.RequestHeader != nil {
		messages, err = headerEvents(ctx, NewHarnessConversationMapper(executor), key, turn, state.TailSeq+1, *completion.RequestHeader)
		if err != nil {
			return nil, err
		}
	}
	messages = append(messages, inputs...)
	messages = append(messages, completion.InjectedMessages...)
	if completion.Message.HasContent() {
		facts := completion.Facts
		facts.Turn, facts.Step = turn.TurnNumber, turn.StepNumber
		messages = append(messages, harness.MessageWithID{ID: messageID, Message: completion.Message, Facts: facts})
	}
	if completion.TokenAnchor != nil && completion.TokenAnchor.EnvelopeDigest != "" {
		copied := *completion.TokenAnchor
		state.TokenAnchor = &copied
	}
	callEvents := toolCallEntries(messageID, turn.TurnNumber, turn.StepNumber, calls)
	if err := appendHarnessTransitionWithEvents(ctx, executor, key, &historyTurnUUID, state, messages, callEvents); err != nil {
		return nil, err
	}
	if len(calls) == 0 {
		return nil, nil
	}
	mapper := NewCloudHarnessMapper(executor)
	_, immediateDispatch := completion.Pending.(harness.ToolWork)
	mcpReadOnly, err := resolveBatchMCPReadOnlyTx(ctx, executor, key.Scope.SessionUUID, key.UUID, calls)
	if err != nil {
		return nil, err
	}
	pools := make([]string, len(calls))
	concurrencySafe := make([]bool, len(calls))
	for index, call := range calls {
		pools[index] = sessioncontract.HarnessToolPool(call.Name)
		concurrencySafe[index] = resolveToolConcurrencySafe(call.Name, mcpReadOnly)
	}
	dispatchStates := initialBatchDispatchStates(pools, concurrencySafe, immediateDispatch, HarnessMaxParallelToolCalls)
	tools := make([]HarnessTool, 0, len(calls))
	for index, call := range calls {
		tool := HarnessTool{
			MessageID:        messageID,
			CallIndex:        index,
			ApprovalRequired: slices.Contains(approvalIDs, call.ID),
			UUID:             uuid.NewString(),
			CallID:           string(call.ID),
			Name:             call.Name,
			Arguments:        json.RawMessage(call.Arguments),
			Pool:             pools[index],
			ConcurrencySafe:  concurrencySafe[index],
			DispatchState:    dispatchStates[index],
		}
		tools = append(tools, tool)
	}
	if len(tools) == 1 {
		tool := tools[0]
		if err := requireHarnessLease(mapper.InsertTool(ctx, harnessToolInsertParams{
			Key:               key,
			ExecutionTurnUUID: turn.UUID,
			TurnUUID:          historyTurnUUID,
			MessageID:         messageID,
			CallIndex:         0,
			ToolUUID:          tool.UUID,
			CallID:            tool.CallID,
			Name:              tool.Name,
			Arguments:         calls[0].Arguments,
			ApprovalRequired:  tool.ApprovalRequired,
			Pool:              tool.Pool,
			ConcurrencySafe:   tool.ConcurrencySafe,
			DispatchState:     tool.DispatchState,
		})); err != nil {
			return nil, err
		}
	} else {
		batchParams := harnessToolBatchInsertParams{
			Key:               key,
			ExecutionTurnUUID: turn.UUID,
			TurnUUID:          historyTurnUUID,
			MessageID:         messageID,
			ToolUUIDs:         make([]string, len(tools)),
			CallIndices:       make([]int32, len(tools)),
			CallIDs:           make([]string, len(tools)),
			Names:             make([]string, len(tools)),
			Arguments:         make([]string, len(tools)),
			ApprovalRequired:  make([]bool, len(tools)),
			Pools:             make([]string, len(tools)),
			ConcurrencySafe:   make([]bool, len(tools)),
			DispatchStates:    make([]string, len(tools)),
		}
		for i, tool := range tools {
			batchParams.ToolUUIDs[i] = tool.UUID
			batchParams.CallIndices[i] = int32(tool.CallIndex)
			batchParams.CallIDs[i] = tool.CallID
			batchParams.Names[i] = tool.Name
			batchParams.Arguments[i] = calls[i].Arguments
			batchParams.ApprovalRequired[i] = tool.ApprovalRequired
			batchParams.Pools[i] = tool.Pool
			batchParams.ConcurrencySafe[i] = tool.ConcurrencySafe
			batchParams.DispatchStates[i] = tool.DispatchState
		}
		inserted, err := mapper.InsertToolsBatch(ctx, batchParams)
		if err != nil {
			return nil, err
		}
		if inserted != int64(len(tools)) {
			return nil, ErrWorkerEpochMismatch
		}
	}
	return tools, nil
}

func harnessCompletionInputs(ctx context.Context, executor yourbatis.Executor, ref HarnessTurnRef, turn harnessTurnRow, userText string, userBlocks []harness.UserContentBlock) ([]harness.MessageWithID, error) {
	switch turn.TaskKind {
	case "":
		if turn.isChild() {
			prompt, err := loadHarnessDelegationPrompt(ctx, executor, ref, turn)
			if err != nil {
				return nil, err
			}
			if (userText != "" && userText != prompt) || len(userBlocks) > 0 {
				return nil, ErrInvalidState
			}
			return []harness.MessageWithID{{ID: turn.InputEventUUID, Message: harness.DelegationMessage(turn.SessionUUID, prompt)}}, nil
		}
		if userText != "" || len(userBlocks) > 0 {
			return []harness.MessageWithID{{ID: turn.InputEventUUID, Message: harness.NewUserMessage(userText, userBlocks)}}, nil
		}
	case HarnessModelTask:
		batch, err := harnessHistoryToolBatch(ctx, NewCloudHarnessMapper(executor), ref, turn)
		if err != nil {
			return nil, err
		}
		return positionedToolResults(ctx, NewHarnessConversationMapper(executor), turn.historyKey(ref), batch)
	case HarnessCompactionContinueTask:
		if turn.TaskUUID == nil {
			return nil, ErrInvalidState
		}
		var prompt string
		var err error
		if turn.isChild() {
			prompt, err = loadHarnessDelegationPrompt(ctx, executor, ref, turn)
		} else {
			prompt, err = loadHarnessOriginalUserPrompt(ctx, executor, ref, turn.InputEventUUID)
		}
		if err != nil {
			return nil, err
		}
		id, message := harness.CompactionContinuation(*turn.TaskUUID, prompt)
		return []harness.MessageWithID{{ID: id, Message: message}}, nil
	case HarnessTurnContinueTask:
		if turn.TaskUUID == nil {
			return nil, ErrInvalidState
		}
		continued, err := turn.decodeContinueMessages()
		if err != nil || len(continued) == 0 {
			return nil, ErrInvalidState
		}
		results := make([]harness.MessageWithID, 0, len(continued))
		for index, item := range continued {
			if item.Text == "" || item.Source == nil || item.Source.Kind == "" || item.Source.Kind == "plugin" {
				return nil, ErrInvalidState
			}
			id := item.ID
			if id == "" {
				id = fmt.Sprintf("%s:turn-continue:%d", *turn.TaskUUID, index)
			}
			results = append(results, harness.MessageWithID{
				ID:      id,
				Message: harness.UserMessage{Text: item.Text, Source: item.Source},
			})
		}
		return results, nil
	}
	return nil, ErrInvalidState
}

func harnessHistoryToolBatch(ctx context.Context, mapper CloudHarnessMapper, ref HarnessTurnRef, turn harnessTurnRow) ([]harnessToolRow, error) {
	if turn.ToolUUID == nil {
		return nil, ErrInvalidState
	}
	return loadHarnessToolBatch(ctx, mapper, ref, *turn.ToolUUID)
}

func settleFailedHarnessHistory(ctx context.Context, executor yourbatis.Executor, scope HarnessTurnRef, turn harnessTurnRow) error {
	if turn.TaskKind == HarnessCompactionTask {
		return nil
	}
	ref := turn.reference(scope)
	key := turn.historyKey(scope)
	state, err := lockHarnessThreadState(ctx, executor, key)
	if err != nil {
		return err
	}
	if turn.TaskKind == HarnessModelTask {
		batch, err := harnessHistoryToolBatch(ctx, NewCloudHarnessMapper(executor), ref, turn)
		if err != nil {
			return err
		}
		results, err := positionedToolResults(ctx, NewHarnessConversationMapper(executor), key, batch)
		if err != nil {
			return err
		}
		return appendHarnessTransition(ctx, executor, key, new(turn.historyTurnUUID()), state, results)
	}
	if err := discardUnvalidatedHarnessHistory(ctx, NewHarnessConversationMapper(executor), key, turn.historyTurnUUID(), &state); err != nil {
		return err
	}
	state.Version++
	return saveHarnessTransition(ctx, executor, key, state)
}

func discardUnvalidatedHarnessHistory(ctx context.Context, mapper HarnessConversationMapper, key harnessThreadKey, turnUUID string, state *harnessThreadState) error {
	records, err := mapper.ListTurnMessages(ctx, key, turnUUID)
	if err != nil {
		return err
	}
	for _, record := range records {
		message, err := decodeHarnessMessage(record)
		if err != nil {
			return err
		}
		if _, committed := message.(harness.AssistantMessage); committed {
			return nil
		}
	}
	if len(records) == 0 {
		return nil
	}
	data, err := encodeHarnessEntryPayload(harness.EntryKindTurnDiscarded, harness.SequencedEntry{
		TurnDiscarded: &harness.TurnDiscardedPayload{TurnUUID: turnUUID},
	})
	if err != nil {
		return err
	}
	nextSeq, err := appendHarnessEntries(ctx, mapper, key, &turnUUID, state.TailSeq, []harnessAppendEntry{{
		ID:   "turn:" + turnUUID + ":discard",
		Kind: harness.EntryKindTurnDiscarded,
		Data: data,
	}})
	if err != nil || nextSeq == state.TailSeq {
		return err
	}
	state.TailSeq = nextSeq
	latestRow, found, err := mapper.FindLatestVisibleMessageAt(ctx, key)
	if err != nil {
		return err
	}
	if found {
		ts := latestRow.CreatedAt
		state.LatestMessageAt = &ts
	} else {
		state.LatestMessageAt = state.PrunedLatestMessageAt
	}
	state.SetLatestMessageNow = false
	return nil
}
