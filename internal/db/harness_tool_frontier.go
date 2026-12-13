package db

import (
	"context"
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

func resolveBatchMCPReadOnlyTx(ctx context.Context, executor yourbatis.Executor, sessionUUID, threadUUID string, calls []harness.ToolCall) (map[string]bool, error) {
	hasMCP := false
	for _, call := range calls {
		if sessioncontract.IsMCPToolName(call.Name) {
			hasMCP = true
			break
		}
	}
	if !hasMCP {
		return nil, nil
	}
	rows, err := NewHarnessMCPMapper(executor).ListCatalogs(ctx, sessionUUID, threadUUID)
	if err != nil {
		return nil, err
	}
	readOnly := make(map[string]bool)
	for _, row := range rows {
		if len(row.ToolsJSON) == 0 {
			continue
		}
		var tools []HarnessMCPCatalogTool
		if err := json.Unmarshal(row.ToolsJSON, &tools); err != nil {
			continue
		}
		for _, tool := range tools {
			if tool.ReadOnly {
				readOnly[tool.Name] = true
			}
		}
	}
	return readOnly, nil
}

func resolveToolConcurrencySafe(name string, mcpReadOnly map[string]bool) bool {
	if sessioncontract.IsMCPToolName(name) {
		return mcpReadOnly[name]
	}
	return sessioncontract.HarnessToolConcurrencySafe(name)
}

func initialBatchDispatchStates(pools []string, concurrencySafe []bool, immediateDispatch bool, maxParallel int) []string {
	states := make([]string, len(pools))
	if !immediateDispatch {
		for index, pool := range pools {
			if pool != "" {
				states[index] = HarnessToolDispatchPendingApproval
			}
		}
		return states
	}
	batch := make([]harnessToolRow, len(pools))
	for index, pool := range pools {
		if pool != "" {
			states[index] = HarnessToolDispatchStaged
		}
		batch[index] = harnessToolRow{
			Pool:            pool,
			ConcurrencySafe: concurrencySafe[index],
			DispatchState:   states[index],
		}
	}
	for _, index := range selectFrontierPromotions(batch, maxParallel) {
		states[index] = HarnessToolDispatchQueued
	}
	return states
}

func selectFrontierPromotions(batch []harnessToolRow, maxParallel int) []int {
	if maxParallel <= 0 {
		maxParallel = HarnessMaxParallelToolCalls
	}
	inFlight := 0
	var promote []int
	parallelOpen := false
	for index := range batch {
		item := batch[index]
		if item.Result != nil || item.DispatchState == HarnessToolDispatchCancelled {
			continue
		}
		if item.Decision == "deny" {
			continue
		}
		if item.SubagentThreadUUID != nil {
			continue
		}
		if item.Pool == "" {
			if !item.ConcurrencySafe {
				break
			}
			continue
		}
		if item.DispatchState == HarnessToolDispatchPendingApproval {
			break
		}
		if !item.ConcurrencySafe {
			if parallelOpen {
				break
			}
			if item.DispatchState == HarnessToolDispatchStaged {
				promote = append(promote, index)
			}
			break
		}
		parallelOpen = true
		switch item.DispatchState {
		case HarnessToolDispatchQueued, HarnessToolDispatchWaitingSandbox, HarnessToolDispatchDispatched:
			inFlight++
		case HarnessToolDispatchStaged:
			if inFlight+len(promote) < maxParallel {
				promote = append(promote, index)
			}
		}
	}
	return promote
}

func promoteToolBatchFrontierTx(ctx context.Context, mapper CloudHarnessMapper, ref HarnessTurnRef, batch []harnessToolRow, maxParallel int) (int, error) {
	indexes := selectFrontierPromotions(batch, maxParallel)
	promoted := 0
	for _, index := range indexes {
		rows, err := mapper.PromoteStagedToolExecution(ctx, ref, batch[index].UUID)
		if err != nil {
			return promoted, err
		}
		if rows > 0 {
			batch[index].DispatchState = HarnessToolDispatchQueued
			promoted++
		}
	}
	return promoted, nil
}
