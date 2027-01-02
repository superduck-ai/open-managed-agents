import type { ToolCallBlock } from "@deepseek-ai/dsh-llm";
import { object, type Payload } from "../json.ts";
import type { ApprovalDecision, ToolApproval, ToolExecutionBridge } from "./contracts.ts";

const approvals = new WeakMap<ToolExecutionBridge, Map<string, Promise<ApprovalDecision>>>();
const prefetched = new WeakMap<ToolExecutionBridge, WeakMap<readonly ToolCallBlock[], Set<string>>>();
const callIndexes = new WeakMap<readonly ToolCallBlock[], Map<string, number>>();

function indexOfCall(calls: readonly ToolCallBlock[], callId: string): number | undefined {
  let index = callIndexes.get(calls);
  if (!index) {
    index = new Map();
    for (let i = 0; i < calls.length; i++) {
      const id = calls[i]!.id;
      if (!index.has(id)) index.set(id, i);
    }
    callIndexes.set(calls, index);
  }
  return index.get(callId);
}

export function approveToolCall(bridge: ToolExecutionBridge, request: ToolApproval, signal: AbortSignal): Promise<ApprovalDecision> {
  let calls = approvals.get(bridge);
  if (!calls) approvals.set(bridge, calls = new Map());
  let approval = calls.get(request.callId);
  if (!approval) {
    approval = bridge.approve(request, signal);
    calls.set(request.callId, approval);
  }
  return approval;
}

export function releaseToolApproval(bridge: ToolExecutionBridge, callId: string): void {
  approvals.get(bridge)?.delete(callId);
}

export function clearToolApprovals(bridge: ToolExecutionBridge): void {
  approvals.delete(bridge);
  prefetched.delete(bridge);
}

export function prefetchMcpApprovals(
  bridge: ToolExecutionBridge, calls: readonly ToolCallBlock[], callId: string,
  registered: (name: string) => boolean, signal: AbortSignal,
  canPrefetch?: (name: string, input: Payload) => boolean,
): void {
  let byBatch = prefetched.get(bridge);
  let seen = byBatch?.get(calls);
  if (seen?.has(callId)) return;
  const start = indexOfCall(calls, callId);
  if (start === undefined) return;
  if (!byBatch) prefetched.set(bridge, byBatch = new WeakMap());
  if (!seen) byBatch.set(calls, seen = new Set());
  for (let i = start; i < calls.length; i++) {
    const call = calls[i]!;
    if (seen.has(call.id)) break;
    if (!registered(call.name)) break;
    let input: Payload;
    try {
      const parsed = call.arguments ? JSON.parse(call.arguments) : {};
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) break;
      input = object(parsed);
    } catch { break; }
    if (canPrefetch && !canPrefetch(call.name, input)) break;
    seen.add(call.id);
    void approveToolCall(bridge, {
      callId: call.id, toolName: call.name, input, available: true,
    }, signal).catch(() => {});
  }
}
