import { expect, test } from 'bun:test';
import { sandboxToolDefinitions } from '../../../../../oma-brain-dsh/src/sandbox-tools/definitions';
import { webToolDefinitions } from '../../../../../oma-brain-dsh/src/web-tools/definitions';
import { estimateContextParts } from './sessionContextBreakdown';
import type { QuickstartSessionEvent } from '../types';

const start = { type: 'span.model_request_start', id: 'request' };
const end = { type: 'span.model_request_end', model_request_start_id: start.id };
const message = { type: 'user.message', content: [{ type: 'text', text: 'test'.repeat(50) }] };
const agent = { system: 'instructions', tools: [{ type: 'agent_toolset_20260401' }] };

function estimate(events: QuickstartSessionEvent[], used = 5000, snapshot: unknown = agent) {
  return estimateContextParts(events, events.indexOf(end), snapshot, used);
}

test('does not reconstruct a missing request or reuse history across compaction', () => {
  expect(estimate([message, { ...start, id: 'wrong' }, end])).toEqual([]);
  expect(estimate([message, start, { type: 'agent.thread_context_compacted' }, end])).toEqual([]);
  const events = [message, { type: 'agent.thread_context_compacted' }, start, message, end, message];
  expect(estimate(events, 5000, {})).toEqual([]);
});

test('never prices hidden reasoning, image bytes, file references, configuration or later agent updates', () => {
  const events = [
    { type: 'agent.thinking', content: 'secret' },
    {
      type: 'user.message',
      content: [
        { type: 'document', source: { type: 'file', file_id: 'file' } },
        { type: 'image', source: { type: 'base64', data: 'A'.repeat(4000) } },
      ],
    },
    start,
    end,
    { type: 'session.updated', agent },
  ];
  expect(estimate(events)).toEqual([]);
  expect(
    estimate([start, end], 100, {
      tools: [{ type: 'mcp_toolset', mcp_server_name: 'server' }],
      skills: [{ skill_id: 'skill' }],
    }),
  ).toEqual([]);
});

test('compaction drops prior messages but preserves the last agent update before the request', () => {
  const events = [
    { type: 'session.updated', agent: { system: 'abcd', tools: [] } },
    message,
    { type: 'agent.thread_context_compacted' },
    start,
    end,
    { type: 'session.updated', agent },
  ];
  expect(estimate(events, 100)).toEqual([
    { kind: 'system', tokens: 5 },
    { kind: 'unknown', tokens: 95 },
  ]);
});

test('uses only the matched request prefix and the agent configured at that time', () => {
  const events = [
    { type: 'session.updated', agent: { system: 'abcd' } },
    message,
    start,
    message,
    end,
    { type: 'session.updated', agent },
  ];
  expect(estimate(events, 100)).toEqual([
    { kind: 'system', tokens: 5 },
    { kind: 'messages', tokens: 58 },
    { kind: 'unknown', tokens: 37 },
  ]);
  expect(estimate(events, 20).reduce((sum, part) => sum + part.tokens, 0)).toBe(20);
});

test('splits visible sources once and leaves unobserved input unattributed', () => {
  const parts = estimate([
    message,
    { type: 'agent.message', content: 'text' },
    { type: 'user.message', content: [{ type: 'document', source: { type: 'text', data: 'file' } }] },
    { type: 'agent.tool_use', name: 'Bash', input: { command: 'ls' } },
    { type: 'agent.tool_result', content: [{ type: 'text', text: 'file' }] },
    { type: 'agent.mcp_tool_use', name: 'lookup', input: {} },
    { type: 'agent.mcp_tool_result', content: 'abcd' },
    { type: 'agent.thread_message_received', content: 'abcd' },
    { type: 'agent.thread_message_sent', content: 'ignored' },
    start,
    { type: 'agent.message', content: 'ignored' },
    end,
    { type: 'agent.tool_result', content: 'ignored' },
  ]);
  expect(parts.map((part) => part.kind)).toEqual([
    'system',
    'tools',
    'messages',
    'documents',
    'calls',
    'results',
    'mcp',
    'threads',
    'unknown',
  ]);
  expect(Object.fromEntries(parts.map((part) => [part.kind, part.tokens]))).toMatchObject({
    messages: 67,
    documents: 9,
    results: 9,
    mcp: 9,
    threads: 9,
  });
  expect(parts.reduce((sum, part) => sum + part.tokens, 0)).toBe(5000);
});

test('prices enabled tool definitions against the Brain schemas without bundling them in the browser', () => {
  for (const { name, description, inputSchema: parameters } of [...sandboxToolDefinitions(), ...webToolDefinitions()]) {
    const tools = [
      {
        type: 'agent_toolset_20260401',
        default_config: { enabled: false },
        configs: [{ name: name.toLowerCase(), enabled: true }],
      },
    ];
    expect(estimate([start, end], 5000, { tools })[0]).toEqual({
      kind: 'tools',
      tokens: Math.ceil(JSON.stringify({ name, description, parameters }).length / 4) + 4,
    });
  }
  const tools = [{ type: 'custom', name: 'sum', description: 'sum', input_schema: { type: 'object' } }];
  expect(estimate([start, end], 5000, { tools })[0].kind).toBe('tools');
});
