import type { RequestImageAttachment } from "@deepseek-ai/dsh-attachment";
import { imageTarget, imagePlaceholder, imagePolicy } from "./images.ts";
import type { AttachmentStore } from "@deepseek-ai/dsh-attachment";
import type { JSONSchema7, LanguageModelV4CallOptions, LanguageModelV4Message, LanguageModelV4Prompt, SharedV4ProviderOptions } from "@ai-sdk/provider";
import {
  LlmError, attributionHeaders, requiredImageOffload, IMAGE_OFFLOAD_REQUIRED_CODE, type AssistantMessage, type ContentBlock, type GenerateOptions, type ToolResultMessage,
} from "@deepseek-ai/dsh-llm";
import type { AiSdkRoute } from "./route.ts";

const wireEffortLevels = ["low", "medium", "high", "xhigh", "max"] as const;
const EPHEMERAL_CACHE_CONTROL = { type: "ephemeral" } as const;
const ANTHROPIC_CACHE_PROVIDER_OPTIONS: SharedV4ProviderOptions = {
  anthropic: { cacheControl: EPHEMERAL_CACHE_CONTROL },
};

function isWireEffort(value: unknown): value is (typeof wireEffortLevels)[number] {
  return typeof value === "string" && (wireEffortLevels as readonly string[]).includes(value);
}

type AssistantPart = Extract<LanguageModelV4Message, { role: "assistant" }>["content"][number];
type UserPart = Extract<LanguageModelV4Message, { role: "user" }>["content"][number];
type ImageBlock = Extract<ContentBlock, { type: "image" }>;

interface ReplayBlocks {
  response?: { format?: string };
  blocks?: SignedReasoning[];
}

interface SignedReasoning {
  signature?: string;
  redactedData?: string;
  itemId?: string;
  reasoningEncryptedContent?: string;
}

export async function callOptions(options: GenerateOptions, route: AiSdkRoute, attachments?: AttachmentStore): Promise<LanguageModelV4CallOptions> {
  const requestedMaxOutputTokens = options.maxTokens ?? route.maxOutputTokens;
  const maxOutputTokens = route.maxOutputTokensLimit === undefined ? requestedMaxOutputTokens
    : Math.min(requestedMaxOutputTokens ?? route.maxOutputTokensLimit, route.maxOutputTokensLimit);
  const { messages, images } = scanMessages(options.messages);
  let versions: Map<string, RequestImageAttachment> | undefined;
  let policy: ReturnType<typeof imagePolicy> | undefined;
  if (images.length > 0) {
    policy = imagePolicy(route.imageInput);
    const countOffload = requiredImageOffload(messages, { representation: "base64", maxImages: policy.maxImages }, () => 0);
    if (countOffload > 0) throw new LlmError("Image count budget exceeded", IMAGE_OFFLOAD_REQUIRED_CODE, { offloadImages: countOffload });
    versions = await loadImageVersions(images, route, attachments, options.signal);
  }
  const isAnthropic = route.replayFormat === "oma-messages-v1";
  const content = buildPrompt(options.system, messages, route, versions, isAnthropic);
  if (images.length > 0 && policy && versions) {
    const imageBytes = images.reduce((sum, block) => sum + base64Length(versions.get(block.attachment.attachmentId)!.bytes), 0);
    const maxBytes = availableImageBytes(route.maxRequestBodyBytes, base64Length(policy.maxBytes), imageBytes, { prompt: content, tools: options.tools });
    const offloadImages = requiredImageOffload(messages,
      { representation: "base64", maxImages: policy.maxImages, maxBytes },
      block => versions.get(block.attachment.attachmentId)!.bytes);
    if (offloadImages > 0) throw new LlmError("Image request budget exceeded", IMAGE_OFFLOAD_REQUIRED_CODE, { offloadImages });
  }
  const tools = buildTools(options.tools, isAnthropic);
  return {
    prompt: content,
    headers: attributionHeaders(),
    ...(tools ? { tools } : {}),
    ...(maxOutputTokens !== undefined ? { maxOutputTokens } : {}),
    ...(options.temperature !== undefined ? { temperature: options.temperature } : {}),
    ...(options.stop?.length ? { stopSequences: options.stop } : {}),
    ...(options.signal ? { abortSignal: options.signal } : {}),
    ...providerOptionsFor(options, route),
    ...messageReasoning(options, route),
  };
}

function base64Length(bytes: number): number {
  return 4 * Math.ceil(bytes / 3);
}

function scanMessages(input: GenerateOptions["messages"]): {
  messages: GenerateOptions["messages"];
  images: ImageBlock[];
} {
  let messages: GenerateOptions["messages"] | undefined;
  const images: ImageBlock[] = [];
  for (let i = 0; i < input.length; i++) {
    const message = input[i]!;
    let current = message;
    if (message.role === "tool" && message.isError) {
      let hasNonText = false;
      for (let j = 0; j < message.content.length; j++) {
        if (message.content[j]!.type !== "text") {
          hasNonText = true;
          break;
        }
      }
      if (hasNonText) {
        if (!messages) messages = input.slice(0, i);
        current = { ...message, content: message.content.filter(block => block.type === "text") };
      }
    }
    if (messages) messages.push(current);
    for (let j = 0; j < current.content.length; j++) {
      const block = current.content[j]!;
      if (block.type === "image" && !block.offloaded) images.push(block);
    }
  }
  return { messages: messages ?? input, images };
}

async function loadImageVersions(
  images: readonly ImageBlock[],
  route: AiSdkRoute,
  attachments: AttachmentStore | undefined,
  signal: AbortSignal | undefined,
): Promise<Map<string, RequestImageAttachment>> {
  if (!attachments) throw new LlmError("Image attachment storage is unavailable", "INVALID_ARGS");
  const unique: ImageBlock[] = [];
  const seen = new Set<string>();
  for (let i = 0; i < images.length; i++) {
    const image = images[i]!;
    const id = image.attachment.attachmentId;
    if (!seen.has(id)) {
      seen.add(id);
      unique.push(image);
    }
  }
  const loaded = await Promise.all(
    unique.map((image) => attachments.readImageRequest(image.attachment, imageTarget(image.attachment, route.imageInput), signal)),
  );
  const versions = new Map<string, RequestImageAttachment>();
  for (let i = 0; i < unique.length; i++) {
    versions.set(unique[i]!.attachment.attachmentId, loaded[i]!);
  }
  return versions;
}

function sortTools<T extends { name: string }>(tools: readonly T[]): readonly T[] {
  let sorted = true;
  for (let i = 1; i < tools.length; i++) {
    if (tools[i - 1]!.name > tools[i]!.name) {
      sorted = false;
      break;
    }
  }
  if (sorted) return tools;
  return [...tools].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
}

function buildTools(tools: GenerateOptions["tools"], isAnthropic: boolean): LanguageModelV4CallOptions["tools"] {
  if (!tools?.length) return undefined;
  const ordered = sortTools(tools);
  const lastIndex = ordered.length - 1;
  return ordered.map((tool, index) => ({
    type: "function" as const,
    name: tool.name,
    description: tool.description,
    inputSchema: tool.parameters as JSONSchema7,
    ...(isAnthropic && index === lastIndex ? { providerOptions: ANTHROPIC_CACHE_PROVIDER_OPTIONS } : {}),
  }));
}

function providerOptionsFor(options: GenerateOptions, route: AiSdkRoute): Pick<LanguageModelV4CallOptions, "providerOptions"> {
  const effort = options.reasoningEffort;
  if (route.replayFormat !== "oma-messages-v1" || !isWireEffort(effort)) {
    return route.providerOptions ? { providerOptions: route.providerOptions } : {};
  }
  return { providerOptions: { ...route.providerOptions, anthropic: { ...route.providerOptions?.anthropic, effort } } };
}

function messageReasoning(options: GenerateOptions, route: AiSdkRoute): Pick<LanguageModelV4CallOptions, "reasoning"> {
  const effort = options.reasoningEffort;
  if (route.replayFormat === "oma-messages-v1" || !isWireEffort(effort)) return {};
  return { reasoning: effort };
}

function buildPrompt(
  baseSystem: string | undefined,
  inputMessages: GenerateOptions["messages"],
  route: AiSdkRoute,
  versions: Map<string, RequestImageAttachment> | undefined,
  isAnthropic: boolean,
): LanguageModelV4Prompt {
  const system = baseSystem ? [baseSystem] : [];
  const toolNames = new Map<string, string>();
  const messages: LanguageModelV4Prompt = [];
  let pendingToolImages: UserPart[] = [];
  for (let i = 0; i < inputMessages.length; i++) {
    const message = inputMessages[i]!;
    if (message.role !== "tool" && pendingToolImages.length) {
      messages.push({ role: "user", content: pendingToolImages });
      pendingToolImages = [];
    }
    if (message.role === "system") {
      for (let j = 0; j < message.content.length; j++) system.push(textOf(message.content[j]!));
    } else if (message.role === "assistant") {
      messages.push({ role: "assistant", content: assistantParts(message, route, toolNames) });
    } else if (message.role === "tool") {
      const content = userParts(message.content, versions);
      const images = route.toolImagesAsUser ? content.filter(part => part.type === "file") : [];
      if (images.length) {
        pendingToolImages.push({ type: "text", text: `Image output for tool call ${message.toolCallId}:` }, ...images);
        messages.push({ role: "tool", content: [toolResult(message, toolNames, content.filter(part => part.type === "text"))] });
      } else {
        messages.push({ role: "tool", content: [toolResult(message, toolNames, content)] });
      }
    } else if (message.role === "user") {
      messages.push({ role: "user", content: userParts(message.content, versions) });
    } else {
      throw new LlmError(`Unsupported model input role: ${message.role}`, "INVALID_ARGS");
    }
  }
  if (pendingToolImages.length) messages.push({ role: "user", content: pendingToolImages });
  if (isAnthropic) applyAnthropicHistoryCacheControl(messages);
  if (!system.length) return messages;
  const systemText = system.length === 1 ? system[0]! : system.join("\n\n");
  const systemMessage: LanguageModelV4Message = isAnthropic && systemText.trim().length > 0
    ? { role: "system", content: systemText, providerOptions: ANTHROPIC_CACHE_PROVIDER_OPTIONS }
    : { role: "system", content: systemText };
  return [systemMessage, ...messages];
}

function wireRole(message: LanguageModelV4Message): "assistant" | "user" {
  return message.role === "assistant" ? "assistant" : "user";
}

function withAnthropicCacheControl(existing?: SharedV4ProviderOptions): SharedV4ProviderOptions {
  if (!existing) return ANTHROPIC_CACHE_PROVIDER_OPTIONS;
  return {
    ...existing,
    anthropic: {
      ...existing.anthropic,
      cacheControl: EPHEMERAL_CACHE_CONTROL,
    },
  };
}

function findAssistantCacheablePart(content: readonly AssistantPart[]): AssistantPart | undefined {
  let index = content.length - 1;
  while (index >= 0) {
    while (index >= 0 && content[index]!.type === "reasoning") index--;
    if (index < 0) return undefined;
    let lastToolCall: AssistantPart | undefined;
    let lastNonToolCall: AssistantPart | undefined;
    while (index >= 0 && content[index]!.type !== "reasoning") {
      const part = content[index]!;
      if (part.type === "tool-call") {
        if (!lastToolCall) lastToolCall = part;
      } else if (part.type !== "text" || part.text.trim().length > 0) {
        if (!lastNonToolCall) lastNonToolCall = part;
      }
      index--;
    }
    if (lastToolCall) return lastToolCall;
    if (lastNonToolCall) return lastNonToolCall;
  }
  return undefined;
}

function markMessageCacheControl(message: LanguageModelV4Message): boolean {
  if (message.role === "assistant") {
    const target = findAssistantCacheablePart(message.content);
    if (!target) return false;
    target.providerOptions = withAnthropicCacheControl(target.providerOptions);
    return true;
  }
  if (message.role === "user") {
    for (let i = message.content.length - 1; i >= 0; i--) {
      const part = message.content[i]!;
      if (part.type === "file" || (part.type === "text" && part.text.length > 0)) {
        part.providerOptions = withAnthropicCacheControl(part.providerOptions);
        return true;
      }
    }
    return false;
  }
  if (message.role === "tool") {
    for (let i = message.content.length - 1; i >= 0; i--) {
      const part = message.content[i]!;
      if (part.type === "tool-result") {
        part.providerOptions = withAnthropicCacheControl(part.providerOptions);
        return true;
      }
    }
  }
  return false;
}

function applyAnthropicHistoryCacheControl(messages: LanguageModelV4Prompt): void {
  if (messages.length < 2) return;
  const lastRole = wireRole(messages[messages.length - 1]!);
  let cursor = messages.length - 2;
  while (cursor >= 0 && wireRole(messages[cursor]!) === lastRole) cursor--;
  for (; cursor >= 0; cursor--) {
    if (markMessageCacheControl(messages[cursor]!)) return;
  }
}

function userParts(blocks: readonly ContentBlock[], versions: Map<string, RequestImageAttachment> | undefined): UserPart[] {
  const parts = new Array<UserPart>(blocks.length);
  for (let i = 0; i < blocks.length; i++) parts[i] = userPart(blocks[i]!, versions);
  return parts;
}

function userPart(block: ContentBlock, versions: Map<string, RequestImageAttachment> | undefined): UserPart {
  if (block.type === "text") return { type: "text", text: block.text };
  if (block.type === "image") {
    if (block.offloaded) return { type: "text", text: imagePlaceholder(block.attachment) };
    const image = versions!.get(block.attachment.attachmentId)!;
    return { type: "file", mediaType: image.mediaType, data: { type: "data", data: image.data } };
  }
  if (block.type === "oma-document") {
    const { source, title, context, citations } = block.document;
    if (source.type === "text" && !citations?.enabled)
      return { type: "text", text: JSON.stringify({ type: "document", title, context, content: source.data }) };
    const data = source.type === "text" ? { type: "text" as const, text: source.data }
      : source.type === "base64" ? { type: "data" as const, data: source.data }
      : source.type === "url" ? { type: "url" as const, url: new URL(source.url) }
      : { type: "reference" as const, reference: { anthropic: source.file_id } };
    return { type: "file", mediaType: source.type === "text" ? "text/plain" : "application/pdf", data,
      providerOptions: { anthropic: { ...(title ? { title } : {}), ...(context ? { context } : {}), ...(citations ? { citations } : {}) } } };
  }
  throw new LlmError(`Unsupported model input block: ${block.type}`, "INVALID_ARGS");
}

function assistantParts(message: AssistantMessage, route: AiSdkRoute, toolNames: Map<string, string>): AssistantPart[] {
  const replay = message.source.replayState as ReplayBlocks | undefined;
  const signed = replay?.response?.format === route.replayFormat ? replay.blocks : undefined;
  return message.content.map((block, index): AssistantPart => {
    if (block.type === "text") return { type: "text", text: block.text };
    if (block.type === "reasoning") return reasoningPart(block.text, signed?.[index] ?? {}, route);
    if (block.type === "tool-call") {
      toolNames.set(block.id, block.name);
      return { type: "tool-call", toolCallId: block.id, toolName: block.name, input: toolInput(block.arguments) };
    }
    throw new LlmError(`Unsupported model input block: ${block.type}`, "INVALID_ARGS");
  });
}

function reasoningPart(text: string, replay: SignedReasoning, route: AiSdkRoute): AssistantPart {
  if (route.replayFormat === "oma-responses-v1") return { type: "reasoning", text, providerOptions: { openai: {
    ...(replay.itemId ? { itemId: replay.itemId } : {}),
    ...(replay.reasoningEncryptedContent !== undefined ? { reasoningEncryptedContent: replay.reasoningEncryptedContent } : {}),
  } } };
  if (!route.signedReasoning) return { type: "reasoning", text };
  if (replay.signature) return { type: "reasoning", text, providerOptions: { anthropic: { signature: replay.signature } } };
  if (replay.redactedData) return { type: "reasoning", text, providerOptions: { anthropic: { redactedData: replay.redactedData } } };
  return { type: "text", text };
}

function toolResult(message: ToolResultMessage, toolNames: Map<string, string>, content: UserPart[]): Extract<LanguageModelV4Message, { role: "tool" }>["content"][number] {
  let hasFile = false;
  for (let i = 0; i < content.length; i++) {
    if (content[i]!.type === "file") {
      hasFile = true;
      break;
    }
  }
  const toolName = toolNames.get(message.toolCallId) ?? "";
  if (!message.isError && hasFile) {
    return { type: "tool-result", toolCallId: message.toolCallId, toolName, output: { type: "content", value: content } };
  }
  const value = content.length === 1 && content[0]!.type === "text"
    ? content[0]!.text
    : content.filter(part => part.type === "text").map(part => part.text).join("\n");
  return { type: "tool-result", toolCallId: message.toolCallId, toolName,
    output: message.isError ? { type: "error-text", value } : { type: "text", value } };
}

function textOf(block: ContentBlock): string {
  if (block.type !== "text") throw new LlmError(`Unsupported model input block: ${block.type}`, "INVALID_ARGS");
  return block.text;
}

function toolInput(raw: string): unknown {
  try {
    return JSON.parse(raw);
  } catch {
    return { __unparsedToolInput: { raw, len: raw.length } };
  }
}

function availableImageBytes(
  maxRequestBodyBytes: number | undefined,
  policyMaxBase64Bytes: number,
  imageBytes: number,
  payload: { prompt: LanguageModelV4Prompt; tools: GenerateOptions["tools"] },
): number {
  if (maxRequestBodyBytes === undefined) return policyMaxBase64Bytes;
  const budgetCap = maxRequestBodyBytes - 128 * 1024;
  const upperBoundNonImage = estimateJsonBytesUpperBound(payload) - imageBytes;
  const lowerBoundAvailable = Math.max(0, budgetCap - upperBoundNonImage);
  if (lowerBoundAvailable >= policyMaxBase64Bytes) return policyMaxBase64Bytes;
  if (lowerBoundAvailable >= imageBytes) return Math.min(policyMaxBase64Bytes, lowerBoundAvailable);
  const exactNonImage = estimateJsonBytes(payload) - imageBytes;
  return Math.min(policyMaxBase64Bytes, Math.max(0, budgetCap - exactNonImage));
}

export function estimateJsonBytes(value: unknown): number {
  return estimateJsonValueBytes(value, jsonStringBytes) ?? 0;
}

export function estimateJsonBytesUpperBound(value: unknown): number {
  return estimateJsonValueBytes(value, upperBoundStringBytes) ?? 0;
}

function estimateJsonValueBytes(value: unknown, stringBytes: (str: string) => number): number | undefined {
  if (value === null) return 4;
  switch (typeof value) {
    case "string":
      return stringBytes(value);
    case "number":
      return Number.isFinite(value) ? String(value).length : 4;
    case "boolean":
      return value ? 4 : 5;
    case "object":
      return estimateJsonObjectBytes(value, stringBytes);
    default:
      return undefined;
  }
}

function estimateJsonObjectBytes(value: object, stringBytes: (str: string) => number): number | undefined {
  if (value instanceof Uint8Array) return 2 + base64Length(value.byteLength);
  if (Array.isArray(value)) {
    let bytes = 2;
    for (let i = 0; i < value.length; i++) {
      if (i > 0) bytes += 1;
      const itemBytes = estimateJsonValueBytes(value[i], stringBytes);
      bytes += itemBytes === undefined ? 4 : itemBytes;
    }
    return bytes;
  }
  const maybeToJson = (value as { toJSON?: unknown }).toJSON;
  if (typeof maybeToJson === "function") {
    return estimateJsonValueBytes(maybeToJson.call(value), stringBytes);
  }
  let bytes = 2;
  let first = true;
  const record = value as Record<string, unknown>;
  for (const key in record) {
    if (!Object.hasOwn(record, key)) continue;
    const propBytes = estimateJsonValueBytes(record[key], stringBytes);
    if (propBytes === undefined) continue;
    if (!first) bytes += 1;
    first = false;
    bytes += stringBytes(key) + 1 + propBytes;
  }
  return bytes;
}

function upperBoundStringBytes(str: string): number {
  return 2 + 6 * str.length;
}

function jsonStringBytes(str: string): number {
  let bytes = 2;
  const len = str.length;
  for (let i = 0; i < len; i++) {
    const code = str.charCodeAt(i);
    if (code >= 0x20 && code < 0x80 && code !== 0x22 && code !== 0x5c) {
      bytes += 1;
    } else if (code < 0x80) {
      bytes += (code === 0x22 || code === 0x5c || code === 0x08 || code === 0x09 || code === 0x0a || code === 0x0c || code === 0x0d) ? 2 : 6;
    } else if (code < 0x800) {
      bytes += 2;
    } else if (code >= 0xd800 && code <= 0xdfff) {
      if (code <= 0xdbff && i + 1 < len) {
        const next = str.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          bytes += 4;
          i += 1;
          continue;
        }
      }
      bytes += 6;
    } else {
      bytes += 3;
    }
  }
  return bytes;
}
