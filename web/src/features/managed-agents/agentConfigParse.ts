import YAML from 'yaml';
import { agentEditConfigSchema, agentEditValidationMessage } from './agentConfig';
import { createAgentDraftSchema, normalizeCreateAgentDraft } from './agents/create-dialog-model';
import type { AgentEditConfig, CodeFormat, CreateAgentInput } from './types';
import { toRecord } from './utils';

export function parseCreateAgentConfigText(
  text: string,
  format: CodeFormat,
): { ok: true; input: CreateAgentInput } | { ok: false; error: string } {
  if (!text.trim()) {
    return { ok: false, error: 'Agent config is required.' };
  }
  try {
    const parsed = format === 'YAML' ? YAML.parse(text) : JSON.parse(text);
    const record = toRecord(parsed);
    if (!record) {
      return { ok: false, error: 'Agent config must be an object.' };
    }
    const result = createAgentDraftSchema.safeParse(record);
    if (!result.success) {
      return { ok: false, error: agentEditValidationMessage(result.error.issues) };
    }
    return { ok: true, input: normalizeCreateAgentDraft(result.data) };
  } catch (error) {
    const message = error instanceof Error && error.message ? error.message : 'Invalid config.';
    return { ok: false, error: `${format} is not valid: ${message}` };
  }
}

export function parseAgentEditConfigText(
  text: string,
  format: CodeFormat,
): { ok: true; config: AgentEditConfig } | { ok: false; error: string } {
  if (!text.trim()) {
    return { ok: false, error: 'Agent configuration is required.' };
  }

  try {
    const parsed = format === 'YAML' ? YAML.parse(text) : JSON.parse(text);
    const record = toRecord(parsed);
    if (!record) {
      return { ok: false, error: 'Agent configuration must be an object.' };
    }
    const result = agentEditConfigSchema.safeParse(record);
    if (!result.success) {
      return { ok: false, error: agentEditValidationMessage(result.error.issues) };
    }
    return { ok: true, config: result.data };
  } catch (error) {
    const message = error instanceof Error && error.message ? error.message : 'Invalid configuration.';
    return { ok: false, error: `${format} is not valid: ${message}` };
  }
}
