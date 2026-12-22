import { configuredAgentToolPermission } from '../agents/tools/model';
import type { QuickstartSessionEvent } from '../types';
import { objectRecord, toRecord } from '../utils';

const BUILT_IN_SCHEMA_TOKENS = {
  bash: 326,
  read: 203,
  write: 114,
  edit: 153,
  grep: 652,
  glob: 135,
  web_search: 143,
  web_fetch: 128,
};

function textTokens(text: unknown) {
  return typeof text === 'string' ? Math.ceil(text.length / 4) : 0;
}

function toolTokens(value: unknown) {
  if (!Array.isArray(value)) return 0;
  const tools = value.map(objectRecord);
  let tokens = 0;
  for (const [name, size] of Object.entries(BUILT_IN_SCHEMA_TOKENS)) {
    const permission = configuredAgentToolPermission({ tools, mcp_servers: [] }, name);
    if (permission && permission !== 'always_deny') tokens += size;
  }
  for (const tool of tools) {
    if (tool.type !== 'custom' || !toRecord(tool.input_schema)) continue;
    tokens += textTokens(
      JSON.stringify({ name: tool.name, description: tool.description, parameters: tool.input_schema }),
    );
  }
  return tokens ? tokens + 4 : 0;
}

function requestAgent(events: QuickstartSessionEvent[], start: number, snapshot: unknown) {
  let current = snapshot;
  for (let i = events.length - 1; i >= 0; i--) {
    const event = events[i];
    if (event.type !== 'session.updated' || !event.agent) continue;
    if (i < start) return objectRecord(event.agent);
    current = null;
  }
  return objectRecord(current);
}

function promptWindow(events: QuickstartSessionEvent[], end: number) {
  const request = events[end];
  const id = request?.model_request_start_id ?? request?.request_id;
  if (typeof id !== 'string' || !id) return null;
  let start = -1;
  let first = 0;
  for (let i = end - 1; i >= 0; i--) {
    const event = events[i];
    if (event.type === 'span.model_request_start' && event.id === id) start = i;
    if (event.type === 'agent.thread_context_compacted') {
      first = i + 1;
      break;
    }
  }
  return start < 0 ? null : { first, start };
}

function contentTokens(content: unknown) {
  if (typeof content === 'string') return content ? textTokens(content) + 8 : 0;
  if (!Array.isArray(content)) return 0;
  let total = 0;
  for (const value of content) {
    const block = objectRecord(value);
    const size = block.type === 'text' ? textTokens(block.text) : 0;
    if (size) total += size + 4;
  }
  return total ? total + 4 : 0;
}

function documentTokens(content: unknown) {
  if (!Array.isArray(content)) return 0;
  let total = 0;
  for (const value of content) {
    const block = objectRecord(value);
    if (block.type !== 'document') continue;
    const source = objectRecord(block.source);
    if (source.type === 'text') total += contentTokens(source.data);
  }
  return total;
}

function visibleTokens(events: QuickstartSessionEvent[], first: number, start: number, agent: Record<string, unknown>) {
  const system = textTokens(agent.system);
  const parts = {
    system: system ? system + 4 : 0,
    tools: toolTokens(agent.tools),
    messages: 0,
    documents: 0,
    calls: 0,
    results: 0,
    mcp: 0,
    threads: 0,
  };
  for (let i = first; i < start; i++) {
    const event = events[i];
    switch (event.type) {
      case 'user.message':
      case 'agent.message':
        parts.messages += contentTokens(event.content);
        parts.documents += documentTokens(event.content);
        break;
      case 'agent.tool_use':
      case 'agent.mcp_tool_use':
      case 'agent.custom_tool_use':
        if (event.input != null) parts.calls += textTokens(event.name) + textTokens(JSON.stringify(event.input)) + 4;
        break;
      case 'agent.tool_result':
      case 'agent.custom_tool_result':
      case 'user.custom_tool_result':
      case 'user.tool_result':
        parts.results += contentTokens(event.content);
        break;
      case 'agent.mcp_tool_result':
        parts.mcp += contentTokens(event.content);
        break;
      case 'agent.thread_message_received':
        parts.threads += contentTokens(event.content);
        break;
    }
  }
  return parts;
}

export type ContextPartKind = keyof ReturnType<typeof visibleTokens> | 'unknown';

export function estimateContextParts(events: QuickstartSessionEvent[], end: number, snapshot: unknown, used: number) {
  const window = promptWindow(events, end);
  if (!window) return [];
  const agent = requestAgent(events, window.start, snapshot);
  const parts = visibleTokens(events, window.first, window.start, agent);
  const total = Object.values(parts).reduce((sum, tokens) => sum + tokens, 0);
  if (!total) return [];
  const rows: { kind: ContextPartKind; tokens: number }[] = [];
  const scale = Math.min(1, used / total);
  let cumulative = 0;
  let assigned = 0;
  for (const kind of Object.keys(parts) as Array<keyof typeof parts>) {
    cumulative += parts[kind];
    const next = Math.round(cumulative * scale);
    if (next > assigned) rows.push({ kind, tokens: next - assigned });
    assigned = next;
  }
  if (used > assigned) rows.push({ kind: 'unknown', tokens: used - assigned });
  return rows;
}
