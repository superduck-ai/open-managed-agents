import { platformQuickstartOfficialRequest } from './platformQuickstartOfficialRequest.generated';
import { resolveQuickstartSystem } from './quickstartPromptText';
import {
  buildInitialQuickstartMessage,
  isPlainObject,
  type QuickstartMessage,
  type QuickstartRequestInput,
} from './quickstartContext';

export {
  buildInitialQuickstartMessage,
  buildQuickstartTurnContextText,
  stableStringify,
  type QuickstartMessage,
  type QuickstartRequestInput,
  type QuickstartStep,
} from './quickstartContext';

export type PlatformQuickstartRequest = {
  messages: QuickstartMessage[];
  system: Array<Record<string, unknown>>;
  model: string;
  max_tokens: number;
  tools: Array<Record<string, unknown>>;
  tool_choice: Record<string, unknown>;
  stream: boolean;
};

export const platformQuickstartMaxTokens = platformQuickstartOfficialRequest.max_tokens;
export const platformQuickstartTools = platformQuickstartOfficialRequest.tools;
export const platformQuickstartToolChoice = platformQuickstartOfficialRequest.tool_choice;

export const platformQuickstartToolNames = platformQuickstartTools.map((tool) =>
  typeof tool.name === 'string' ? tool.name : String(tool.type),
);

export function buildPlatformQuickstartRequest(input: QuickstartRequestInput): PlatformQuickstartRequest {
  return {
    messages: input.messages?.length ? input.messages : [buildInitialQuickstartMessage(input)],
    system: resolveQuickstartSystem(input.locale ?? 'en', input.modelID),
    model: input.modelID,
    max_tokens: platformQuickstartMaxTokens,
    tools: quickstartToolsForModel(input.modelID),
    tool_choice: platformQuickstartToolChoice,
    stream: true,
  };
}

function quickstartToolsForModel(modelID: string) {
  return platformQuickstartTools.map((tool) => {
    if (tool.name !== 'build_agent_config') {
      return tool;
    }
    const inputSchema = isPlainObject(tool.input_schema) ? tool.input_schema : {};
    const properties = isPlainObject(inputSchema.properties) ? inputSchema.properties : {};
    return {
      ...tool,
      input_schema: {
        ...inputSchema,
        properties: {
          ...properties,
          model: { type: 'string', const: modelID, description: 'Configured workspace model ID' },
        },
      },
    };
  });
}
