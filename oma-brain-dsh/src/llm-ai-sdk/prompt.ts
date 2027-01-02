import type { RequestImageAttachment } from "@deepseek-ai/dsh-attachment";
import { imageTarget, imagePlaceholder, imagePolicy } from "./images.ts";
import type { AttachmentStore } from "@deepseek-ai/dsh-attachment";
import type { JSONSchema7, LanguageModelV4CallOptions, LanguageModelV4Message, LanguageModelV4Prompt } from "@ai-sdk/provider";
import {
  LlmError, attributionHeaders, requiredImageOffload, IMAGE_OFFLOAD_REQUIRED_CODE, type AssistantMessage, type ContentBlock, type GenerateOptions, type ToolResultMessage,
} from "@deepseek-ai/dsh-llm";
import type { AiSdkRoute, PromptProjection } from "./route.ts";

const wireEffortLevels = ["low", "medium", "high", "xhigh", "max"] as const;

function isWireEffort(value: unknown): value is (typeof wireEffortLevels)[number] {
  return typeof value === "string" && (wireEffortLevels as readonly string[]).includes(value);
}

type AssistantPart = Extract<LanguageModelV4Message, { role: "assistant" }>["content"][number];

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

export async function callOptions(
  options: GenerateOptions,
  route: AiSdkRoute,
  attachments?: AttachmentStore,
  projection?: PromptProjection,
): Promise<LanguageModelV4CallOptions> {
  const requestedMaxOutputTokens = options.maxTokens ?? route.maxOutputTokens;
  const maxOutputTokens = route.maxOutputTokensLimit === undefined ? requestedMaxOutputTokens
    : Math.min(requestedMaxOutputTokens ?? route.maxOutputTokensLimit, route.maxOutputTokensLimit);
  const versions = new Map<string, RequestImageAttachment>();
  const messages = options.messages.map(message => message.role === "tool" && message.isError
    ? { ...message, content: message.content.filter(block => block.type === "text") } : message);
  const images = messages.flatMap(message => message.content).filter((block): block is Extract<ContentBlock, { type: "image" }> => block.type === "image" && !block.offloaded);
  const policy = imagePolicy(route.imageInput);
  if (images.length > 0) {
    const countOffload = requiredImageOffload(messages, { representation: "base64", maxImages: policy.maxImages }, () => 0);
    if (countOffload > 0) throw new LlmError("Image count budget exceeded", IMAGE_OFFLOAD_REQUIRED_CODE, { offloadImages: countOffload });
    if (!attachments) throw new LlmError("Image attachment storage is unavailable", "INVALID_ARGS");
    const uniqueImages = new Map<string, Extract<ContentBlock, { type: "image" }>>();
    for (const image of images) {
      if (!uniqueImages.has(image.attachment.attachmentId)) uniqueImages.set(image.attachment.attachmentId, image);
    }
    const loadAbort = new AbortController();
    const onParentAbort = () => loadAbort.abort(options.signal?.reason);
    options.signal?.addEventListener("abort", onParentAbort, { once: true });
    if (options.signal?.aborted) loadAbort.abort(options.signal.reason);
    try {
      const loaded = await Promise.all(
        [...uniqueImages.entries()].map(async ([id, image]) => [
          id,
          await attachments.readImageRequest(image.attachment, imageTarget(image.attachment, route.imageInput), loadAbort.signal),
        ] as const),
      );
      for (const [id, attachment] of loaded) versions.set(id, attachment);
    } catch (error) {
      loadAbort.abort(error);
      throw error;
    } finally {
      options.signal?.removeEventListener("abort", onParentAbort);
    }
  }
  const content = prompt({ ...options, messages }, route, versions, projection);
  const projectedTools = projection?.tools !== undefined
    ? [...projection.tools]
    : options.tools?.length
      ? options.tools.map((tool) => ({ type: "function" as const, name: tool.name,
        description: tool.description, inputSchema: tool.parameters as JSONSchema7 }))
      : undefined;
  if (images.length > 0) {
    const requestBytes = estimateSerializedBytes(content) + estimateSerializedBytes(projectedTools) + 32;
    const imageBytes = images.reduce((sum, block) => sum + 4 * Math.ceil(versions.get(block.attachment.attachmentId)!.bytes / 3), 0);
    const available = Math.max(0, (route.maxRequestBodyBytes ?? Infinity) - 128 * 1024 - (requestBytes - imageBytes));
    const offloadImages = requiredImageOffload(messages,
      { representation: "base64", maxImages: policy.maxImages, maxBytes: Math.min(4 * Math.ceil(policy.maxBytes / 3), available) },
      block => versions.get(block.attachment.attachmentId)!.bytes);
    if (offloadImages > 0) throw new LlmError("Image request budget exceeded", IMAGE_OFFLOAD_REQUIRED_CODE, { offloadImages });
  }
  return {
    prompt: content,
    headers: attributionHeaders(),
    ...(projectedTools?.length ? { tools: projectedTools } : {}),
    ...(maxOutputTokens !== undefined ? { maxOutputTokens } : {}),
    ...(options.temperature !== undefined ? { temperature: options.temperature } : {}),
    ...(options.stop?.length ? { stopSequences: options.stop } : {}),
    ...(options.signal ? { abortSignal: options.signal } : {}),
    ...providerOptionsFor(options, route),
    ...messageReasoning(options, route),
  };
}

function estimateSerializedBytes(value: unknown): number {
  if (value === null || value === undefined) return 4;
  const kind = typeof value;
  if (kind === "string") return Buffer.byteLength(value as string, "utf8") + 2;
  if (kind === "number" || kind === "boolean") return String(value).length;
  if (value instanceof Uint8Array) return 4 * Math.ceil(value.byteLength / 3) + 2;
  if (value instanceof URL) return Buffer.byteLength(value.href, "utf8") + 2;
  if (Array.isArray(value)) {
    let total = 2;
    for (let i = 0; i < value.length; i++) {
      if (i > 0) total += 1;
      total += estimateSerializedBytes(value[i]);
    }
    return total;
  }
  if (kind === "object") {
    let total = 2;
    let first = true;
    for (const [key, item] of Object.entries(value as Record<string, unknown>)) {
      if (item === undefined) continue;
      if (!first) total += 1;
      first = false;
      total += Buffer.byteLength(key, "utf8") + 3 + estimateSerializedBytes(item);
    }
    return total;
  }
  return 0;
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

function prompt(
  options: GenerateOptions,
  route: AiSdkRoute,
  versions: Map<string, RequestImageAttachment>,
  projection?: PromptProjection,
): LanguageModelV4Prompt {
  const system = options.system ? [options.system] : [];
  const toolNames = new Map<string, string>();
  const messages: LanguageModelV4Prompt = [];
  let pendingToolImages: UserPart[] = [];
  for (const message of options.messages) {
    if (message.role !== "tool" && pendingToolImages.length) {
      messages.push({ role: "user", content: pendingToolImages });
      pendingToolImages = [];
    }
    if (message.role === "system") system.push(...message.content.map(textOf));
    else if (message.role === "assistant") messages.push({ role: "assistant", content: assistantParts(message, route, toolNames) });
    else if (message.role === "tool") {
      const content = message.content.map(block => userPart(block, versions));
      const images = route.toolImagesAsUser ? content.filter(part => part.type === "file") : [];
      if (images.length) {
        pendingToolImages.push({ type: "text", text: `Image output for tool call ${message.toolCallId}:` }, ...images);
        messages.push({ role: "tool", content: [toolResult(message, toolNames, content.filter(part => part.type === "text"), route, projection)] });
      } else messages.push({ role: "tool", content: [toolResult(message, toolNames, content, route, projection)] });
    }
    else if (message.role === "user") {
      messages.push({ role: "user", content: message.content.map(block => userPart(block, versions)) });
    }
    else throw new LlmError(`Unsupported model input role: ${message.role}`, "INVALID_ARGS");
  }
  if (pendingToolImages.length) messages.push({ role: "user", content: pendingToolImages });
  if (!system.length) return messages;
  const systemMessage: LanguageModelV4Message = projection?.systemCacheControl && route.replayFormat === "oma-messages-v1"
    ? { role: "system", content: system.join("\n\n"), providerOptions: { anthropic: { cacheControl: projection.systemCacheControl } } }
    : { role: "system", content: system.join("\n\n") };
  return [systemMessage, ...messages];
}

type UserPart = Extract<LanguageModelV4Message, { role: "user" }>["content"][number];

function userPart(block: ContentBlock, versions: Map<string, RequestImageAttachment>): UserPart {
  if (block.type === "text") return { type: "text", text: block.text };
  if (block.type === "image") {
    if (block.offloaded) return { type: "text", text: imagePlaceholder(block.attachment) };
    const image = versions.get(block.attachment.attachmentId)!;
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

function toolResult(
  message: ToolResultMessage,
  toolNames: Map<string, string>,
  content: UserPart[],
  route: AiSdkRoute,
  projection?: PromptProjection,
): Extract<LanguageModelV4Message, { role: "tool" }>["content"][number] {
  const value = content.filter(part => part.type === "text").map(part => part.text).join("\n");
  const toolName = toolNames.get(message.toolCallId) ?? "";
  const trustedSearchName = projection?.searchToolName ?? "tool_search";
  if (
    !message.isError &&
    route.replayFormat === "oma-messages-v1" &&
    toolName === trustedSearchName &&
    projection?.toolResultOverrides
  ) {
    const refs = projection.toolResultOverrides.get(message.toolCallId);
    if (refs && refs.length > 0) {
      return {
        type: "tool-result",
        toolCallId: message.toolCallId,
        toolName,
        output: {
          type: "content",
          value: refs.map(ref => ({
            type: "custom" as const,
            providerOptions: { anthropic: { type: "tool-reference", toolName: ref.toolName } },
          })),
        },
      };
    }
  }
  return { type: "tool-result", toolCallId: message.toolCallId, toolName,
    output: message.isError ? { type: "error-text", value }
      : content.some(part => part.type === "file") ? { type: "content", value: content } : { type: "text", value } };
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
