import { z } from 'zod';
import { postJsonSseStream } from '../../../../shared/api/streaming';
import { quickstartStreamError } from '../../api';
import { toRecord } from '../../utils';
import { builderToolSchema, type BuilderMessage, type BuilderTool } from './model';
import type { BuilderTurn, TurnInput } from './protocol';

const outputSchema = z.array(
  z.discriminatedUnion('type', [
    z.object({
      type: z.literal('function_call'),
      call_id: z.string(),
      name: z.string(),
      arguments: z.string(),
      status: z.literal('completed').optional(),
    }),
    z.object({
      type: z.literal('message'),
      status: z.literal('completed').optional(),
      phase: z.string().optional(),
      content: z.array(
        z.union([
          z.object({ type: z.literal('output_text'), text: z.string() }),
          z.object({ type: z.literal('refusal'), refusal: z.string() }),
        ]),
      ),
    }),
    z.object({
      type: z.literal('reasoning'),
      id: z.string().optional(),
      summary: z.array(z.record(z.string(), z.unknown())).default([]),
      encrypted_content: z.string().nullish(),
    }),
  ]),
);

function responseInput(messages: BuilderMessage[]) {
  const items: Record<string, unknown>[] = [];
  for (const { role, content } of messages) {
    if (typeof content === 'string') {
      items.push({ role, content });
      continue;
    }
    for (const block of content) {
      switch (block.type) {
        case 'text':
          items.push({
            role,
            content: block.text,
            ...(role === 'assistant' && typeof block.phase === 'string' && block.phase ? { phase: block.phase } : {}),
          });
          break;
        case 'reasoning':
          items.push(block);
          break;
        case 'tool_use':
          items.push({
            type: 'function_call',
            call_id: block.id,
            name: block.name,
            arguments: JSON.stringify(block.input),
          });
          break;
        case 'tool_result':
          items.push({ type: 'function_call_output', call_id: block.tool_use_id, output: String(block.content ?? '') });
          break;
      }
    }
  }
  return items;
}

function completedTurn(output: unknown): BuilderTurn {
  const content: Record<string, unknown>[] = [];
  const tools: BuilderTool[] = [];
  for (const item of outputSchema.parse(output)) {
    if (item.type === 'reasoning') {
      if (item.encrypted_content) content.push(item);
    } else if (item.type === 'function_call') {
      const tool = builderToolSchema.parse({ id: item.call_id, name: item.name, input: JSON.parse(item.arguments) });
      tools.push(tool);
      content.push({ type: 'tool_use', ...tool });
    } else {
      for (const part of item.content) {
        if (part.type === 'refusal') throw new Error(part.refusal);
        if (part.text) content.push({ type: 'text', text: part.text, ...(item.phase ? { phase: item.phase } : {}) });
      }
    }
  }
  if (!tools.length && !content.some((block) => block.type === 'text'))
    throw new Error('The model returned no content.');
  return { message: { role: 'assistant', content }, tools };
}

export async function streamResponsesTurn(input: TurnInput): Promise<BuilderTurn> {
  const tools = input.tools.map((tool) => ({
    type: 'function',
    name: tool.name,
    description: tool.description,
    parameters: tool.input_schema,
    strict: false,
  }));
  let text = '';
  let turn: BuilderTurn | undefined;
  await postJsonSseStream({
    url: `/api/organizations/${encodeURIComponent(input.orgUuid)}/proxy/v1/responses`,
    headers: { 'X-Organization-UUID': input.orgUuid, 'X-Workspace-ID': input.workspaceId },
    body: {
      model: input.model,
      instructions: input.system.map((block) => block.text).join('\n\n'),
      input: responseInput(input.messages),
      max_output_tokens: 8192,
      stream: true,
      store: false,
      ...(tools.length
        ? { tools, tool_choice: 'auto', parallel_tool_calls: false, include: ['reasoning.encrypted_content'] }
        : {}),
    },
    signal: input.signal,
    errorFromResponse: quickstartStreamError,
    onEvent: ({ data, event }) => {
      const type = data.type ?? event;
      const response = toRecord(data.response);
      if (type === 'error' || type === 'response.failed' || data.error) {
        const error = toRecord(response?.error ?? data.error);
        throw new Error(String(error?.message ?? data.message ?? 'Model stream failed.'));
      }
      if (type === 'response.output_text.delta') {
        text += String(data.delta ?? '');
        input.onText(text);
      }
      if (type === 'response.incomplete' || (type === 'response.completed' && response?.status !== 'completed'))
        throw new Error('Model response was incomplete. Retry before applying changes.');
      if (type === 'response.completed') turn = completedTurn(response?.output);
    },
  });
  if (!turn) throw new Error('Model response was incomplete. Retry before applying changes.');
  return turn;
}
