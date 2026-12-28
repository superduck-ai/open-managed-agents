import type { LanguageModelV4FinishReason, LanguageModelV4StreamPart, LanguageModelV4Usage, SharedV4ProviderMetadata } from "@ai-sdk/provider";
import { APICallError } from "@ai-sdk/provider";
import {
  LlmError, ToolCallId, isContextWindowExceededError, isQuotaExceededError,
  type ContentBlock, type FinishReason, type StreamChunk, type TokenUsage,
} from "@deepseek-ai/dsh-llm";

export const UNSUPPORTED_EFFORT_CODE = "UNSUPPORTED_EFFORT";

export interface ModelErrorContext {
  model?: string;
  backend?: string;
  reasoningEffort?: string;
}

const VALID_WIRE_EFFORTS = new Set(["low", "medium", "high", "xhigh", "max"]);
const EFFORT_REJECTION_SIGNAL = /\b(?:unsupported|not supported|does not support|doesn't support|invalid|unknown|unrecognized|unrecognised|unexpected|extra inputs? (?:are )?not permitted|not permitted|not allowed|disallowed|forbidden|must be|should be|allowed values?|supported values?|cannot be used|incompatible|not a valid)\b/i;
const SCHEMA_CONTEXT_ERROR = /\b(?:tools\[\d+\]|tools\.\d+|tool_choice|input_schema|function\.parameters|invalid schema for function)\b|in\s+context\s*=\s*\(|['"]properties['"]\s*,\s*['"](?:effort|reasoning|output_config)['"]/i;
const DIRECT_EFFORT_PHRASE = /(?:does not|doesn't|not)\s+support\s+(?:the\s+)?(?:thinking\s+|reasoning\s+)?effort(?![a-z0-9_])(?!\.[a-z0-9_])|\b(?:unsupported|invalid|unknown|unrecognized|unrecognised|unexpected|disallowed)\s+(?:thinking\s+|reasoning\s+)?effort(?:\s+(?:parameter|level|value|option|setting|field|mode))?(?![a-z0-9_])(?!\.[a-z0-9_])|\b(?:unsupported|invalid|unknown|unrecognized|unrecognised|unexpected)\s+(?:parameter|field|argument|value)[^.\n]{0,60}['"`]effort['"`]/i;

interface BlockState {
  index: number;
  block: ContentBlock;
  ended?: boolean;
  signature?: string;
  redactedData?: string;
  itemId?: string;
  reasoningEncryptedContent?: string;
}

export class AiSdkStream {
  messageID?: string;
  private readonly blocks = new Map<string, BlockState>();
  private readonly states: BlockState[] = [];
  private usage?: TokenUsage;
  private finishReason?: LanguageModelV4FinishReason;

  constructor(
    private readonly replayFormat: string,
    private readonly requestID?: string,
    private readonly errorContext?: ModelErrorContext,
  ) {}

  accept(part: LanguageModelV4StreamPart): StreamChunk[] {
    switch (part.type) {
      case "stream-start": case "raw": case "custom": case "tool-input-end": return [];
      case "response-metadata": this.messageID ??= part.id; return [];
      case "text-start": return this.start(part.id, { type: "text", text: "" });
      case "reasoning-start": return this.start(part.id, { type: "reasoning", text: "" }, part.providerMetadata);
      case "text-delta": return this.text(part.id, part.delta);
      case "reasoning-delta": return this.reasoning(part.id, part.delta, part.providerMetadata);
      case "text-end": return this.end(part.id, "text");
      case "reasoning-end": this.sign(part.id, part.providerMetadata); return this.end(part.id, "reasoning");
      case "tool-input-start": return this.start(part.id, { type: "tool-call", id: ToolCallId(part.id), name: part.toolName, arguments: "" });
      case "tool-input-delta": return this.toolInput(part.id, part.delta);
      case "tool-call": return [...this.toolCall(part.toolCallId, part.toolName, part.input), ...this.end(part.toolCallId, "tool-call")];
      case "finish": this.usage = tokenUsage(part.usage); this.finishReason = part.finishReason; return [];
      case "error": throw modelError(part.error, undefined, this.errorContext);
      default: throw new LlmError(`Unsupported model stream part: ${part.type}`, "TRANSPORT");
    }
  }

  finish(): StreamChunk[] {
    const states = this.states;
    const reason = finishReason(this.finishReason, states.some((state) => state.block.type === "tool-call"));
    if (!reason) throw new LlmError("Model stream has incomplete terminal state", "TRANSPORT");
    if (!states.length) throw new LlmError("Model returned no content", "EMPTY_RESPONSE");
    if (states.some(state => !state.ended)) throw new LlmError("Model stream has unclosed content blocks", "TRANSPORT");
    return [
      ...(this.usage ? [{ type: "usage" as const, usage: this.usage }] : []),
      { type: "finish", reason, replayState: {
        response: { format: this.replayFormat, ...(this.finishReason?.raw !== undefined ? { stopReason: this.finishReason.raw } : {}),
          ...(this.messageID ? { messageID: this.messageID } : {}), ...(this.requestID ? { requestID: this.requestID } : {}) },
        blocks: states.map((state) => ({ index: state.index,
          ...(state.itemId ? { itemId: state.itemId } : {}),
          ...(state.reasoningEncryptedContent !== undefined ? { reasoningEncryptedContent: state.reasoningEncryptedContent } : {}),
          ...(state.signature ? { signature: state.signature } : {}), ...(state.redactedData ? { redactedData: state.redactedData } : {}) })),
      } },
    ];
  }

  private start(id: string, block: ContentBlock, metadata?: SharedV4ProviderMetadata): StreamChunk[] {
    if (this.blocks.has(id) && !this.blocks.get(id)!.ended) return [];
    const state: BlockState = { index: this.states.length, block };
    this.blocks.set(id, state);
    this.states.push(state);
    this.sign(id, metadata);
    return [{ type: "block-start", index: state.index, blockType: block.type }];
  }

  private text(id: string, text: string): StreamChunk[] {
    const state = this.open(id, "text");
    if (state.block.type !== "text" || !text) return [];
    state.block.text += text;
    return [{ type: "text-delta", index: state.index, text }];
  }

  private reasoning(id: string, text: string, metadata?: SharedV4ProviderMetadata): StreamChunk[] {
    const state = this.open(id, "reasoning");
    this.sign(id, metadata);
    if (state.block.type !== "reasoning" || !text) return [];
    state.block.text += text;
    return [{ type: "reasoning-delta", index: state.index, text }];
  }

  private toolInput(id: string, delta: string): StreamChunk[] {
    const state = this.open(id, "tool-call");
    if (state.block.type !== "tool-call" || !delta) return [];
    state.block.arguments += delta;
    return [{ type: "tool-call-delta", index: state.index, id: state.block.id, name: state.block.name, argumentsDelta: delta }];
  }

  private toolCall(id: string, name: string, input: string): StreamChunk[] {
    const started = this.start(id, { type: "tool-call", id: ToolCallId(id), name, arguments: "" });
    const state = this.open(id, "tool-call");
    if (state.block.type !== "tool-call" || state.block.arguments) return started;
    return [...started, ...this.toolInput(id, input)];
  }

  private open(id: string, type: ContentBlock["type"]): BlockState {
    const state = this.blocks.get(id);
    if (!state || state.block.type !== type) throw new LlmError(`Model ${type} delta has no open block`, "TRANSPORT");
    if (state.ended) throw new LlmError(`Model ${type} block already ended`, "TRANSPORT");
    return state;
  }

  private end(id: string, type: ContentBlock["type"]): StreamChunk[] {
    const state = this.open(id, type);
    state.ended = true;
    return [{ type: "block-end", index: state.index, block: closed(state.block) }];
  }

  private sign(id: string, metadata?: SharedV4ProviderMetadata): void {
    const anthropic = metadata?.anthropic as { signature?: unknown; redactedData?: unknown } | undefined;
    const state = this.blocks.get(id);
    if (!state) return;
    if (this.replayFormat === "oma-responses-v1") {
      const openai = metadata?.openai;
      if (typeof openai?.itemId === "string") state.itemId = openai.itemId;
      if (typeof openai?.reasoningEncryptedContent === "string") state.reasoningEncryptedContent = openai.reasoningEncryptedContent;
    }
    if (!anthropic) return;
    if (typeof anthropic.signature === "string") state.signature = (state.signature ?? "") + anthropic.signature;
    if (typeof anthropic.redactedData === "string") state.redactedData = anthropic.redactedData;
  }
}

export function modelError(error: unknown, signal?: AbortSignal, context?: ModelErrorContext): unknown {
  if (signal?.aborted || error instanceof LlmError) return error;
  if (APICallError.isInstance(error)) {
    const message = apiErrorMessage(error);
    const billing = billingError(error.responseBody, error.statusCode);
    if (billing) return billing;
    const overflow = inputRangeOverflow(error, message);
    const effort = !overflow && !isContextWindowExceededError(message) && !isQuotaExceededError(message)
      ? unsupportedEffortError(error, message, context)
      : undefined;
    if (effort) return effort;
    return providerError(message, error.statusCode, retryAfterMs(error.responseHeaders), overflow);
  }
  if (error instanceof Error) return providerError(error.message);
  const message = typeof error === "object" && error && "message" in error ? String(error.message) : String(error);
  return providerError(message);
}

function unsupportedEffortError(error: APICallError, message: string, context?: ModelErrorContext): LlmError | undefined {
  if (error.statusCode !== 400 && error.statusCode !== 422) return undefined;
  const effort = context?.reasoningEffort;
  if (!effort || !VALID_WIRE_EFFORTS.has(effort)) return undefined;
  if (!isEffortRejection(error, message, context?.backend, effort)) return undefined;
  const model = context?.model || "unknown";
  const backend = context?.backend || "unknown";
  return new LlmError(
    `Model "${model}" rejected thinking effort "${effort}" on the "${backend}" API (HTTP ${error.statusCode}). Remove or change model.effort (or set it to Default) and retry.`,
    UNSUPPORTED_EFFORT_CODE,
    { status: error.statusCode },
  );
}

function isEffortRejection(error: APICallError, message: string, backend: string | undefined, effort: string): boolean {
  const parsed = parseJsonRecord(error.responseBody);
  const errorObj = asRecord(parsed?.error);
  const param = typeof errorObj?.param === "string" ? errorObj.param.trim() : "";
  if (param) return isEffortParamName(param, backend);
  if (Array.isArray(parsed?.detail)) {
    const locs = parsed.detail
      .map((item) => asRecord(item)?.loc)
      .filter((loc): loc is unknown[] => Array.isArray(loc));
    if (locs.length > 0) return locs.some((loc) => isEffortDetailLoc(loc, backend));
  }
  const detailText = typeof parsed?.detail === "string" ? parsed.detail : "";
  const combined = [message, detailText].filter(Boolean).join(" ");
  if (!combined || SCHEMA_CONTEXT_ERROR.test(combined)) return false;
  if (matchesBackendEffortParam(combined, backend) && EFFORT_REJECTION_SIGNAL.test(combined)) return true;
  if (matchesDirectEffortRejection(combined, effort)) return true;
  return isContainerEffortRejection(combined, backend);
}

function isEffortParamName(param: string, backend?: string): boolean {
  const normalized = param.trim().toLowerCase().replace(/^body\./, "");
  if (normalized === "effort") return true;
  if (backend === "messages") return normalized === "output_config.effort" || normalized === "output_config";
  if (backend === "chat_completions") return normalized === "reasoning_effort";
  if (backend === "responses") return normalized === "reasoning.effort" || normalized === "reasoning";
  return normalized === "output_config.effort"
    || normalized === "output_config"
    || normalized === "reasoning_effort"
    || normalized === "reasoning.effort"
    || normalized === "reasoning";
}

function isEffortDetailLoc(loc: unknown[], backend?: string): boolean {
  const parts = loc
    .filter((part): part is string | number => typeof part === "string" || typeof part === "number")
    .map((part) => String(part).toLowerCase());
  if (!parts.length) return false;
  const trimmed = parts[0] === "body" ? parts.slice(1) : parts;
  return trimmed.length > 0 && isEffortParamName(trimmed.join("."), backend);
}

function matchesBackendEffortParam(text: string, backend?: string): boolean {
  if (backend === "messages") return /(?<![a-z0-9_.])(?:body\.)?output_config\.effort(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text);
  if (backend === "chat_completions") return /(?<![a-z0-9_.])(?:body\.)?reasoning_effort(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text);
  if (backend === "responses") return /(?<![a-z0-9_.])(?:body\.)?reasoning\.effort(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text);
  return /(?<![a-z0-9_.])(?:body\.)?(?:output_config\.effort|reasoning_effort|reasoning\.effort)(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text);
}

function matchesDirectEffortRejection(text: string, effort: string): boolean {
  if (DIRECT_EFFORT_PHRASE.test(text)) return true;
  const activeEffortValue = new RegExp(
    `(?:^|[\\s:;,('"\\[])(?:thinking\\s+|reasoning\\s+)?effort(?:\\s+(?:parameter|level|value|option|setting|field|mode))?(?:\\s+['"\`]?${effort}['"\`]?)?\\s+(?:is\\s+not\\s+supported|is\\s+unsupported|is\\s+invalid|is\\s+not\\s+allowed|is\\s+not\\s+permitted|must\\s+be|should\\s+be|cannot\\s+be\\s+used)\\b`,
    "i",
  );
  return activeEffortValue.test(text);
}

function isContainerEffortRejection(text: string, backend?: string): boolean {
  if ((!backend || backend === "messages")
    && /(?<![a-z0-9_.])(?:body\.)?output_config(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text)
    && /\b(?:unsupported parameter|extra inputs? (?:are )?not permitted|unrecognized request argument|unrecognised request argument|unknown (?:parameter|field)|unexpected (?:parameter|field)|is not supported|does not support|doesn't support)\b/i.test(text)) {
    return true;
  }
  if ((!backend || backend === "responses")
    && (/\b(?:unsupported parameter|unrecognized request argument|unrecognised request argument|unknown (?:parameter|field)|unexpected (?:parameter|field)|extra inputs? (?:are )?not permitted)\b[^.\n]{0,40}['"`]?(?:body\.)?reasoning(?![a-z0-9_])(?!\.[a-z0-9_])['"`]?(?![a-z0-9_])(?!\.[a-z0-9_])/i.test(text)
      || /(?<![a-z0-9_.])['"`]?(?:body\.)?reasoning(?![a-z0-9_])(?!\.[a-z0-9_])['"`]?\s+(?:is not supported|parameter is not supported)\b/i.test(text))) {
    return true;
  }
  return false;
}

function parseJsonRecord(body: string | undefined): Record<string, unknown> | undefined {
  if (!body) return undefined;
  try {
    return asRecord(JSON.parse(body));
  } catch {
    return undefined;
  }
}

function asRecord(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

function apiErrorMessage(error: APICallError): string {
  try {
    const message = JSON.parse(error.responseBody ?? "").error?.message;
    if (typeof message === "string" && message) return message;
  } catch {}
  return error.message || `Model API HTTP ${error.statusCode ?? "error"}`;
}

export function retryAfterMs(headers?: Record<string, string>, now = Date.now()): number | undefined {
  const value = Object.entries(headers ?? {}).find(([name]) => name.toLowerCase() === "retry-after")?.[1]?.trim();
  if (!value) return undefined;
  const delay = /^\d+(\.\d+)?$/.test(value) ? Number(value) * 1000 : Date.parse(value) - now;
  return Number.isFinite(delay) && delay > 0 ? delay : undefined;
}

function inputRangeOverflow(error: APICallError, message: string): boolean {
  if (error.statusCode !== 400 || !/^<400> InternalError\.Algo\.InvalidParameter: Range of input length should be \[1, [1-9]\d*\]$/.test(message)) return false;
  const body: unknown = error.requestBodyValues;
  if (!body || typeof body !== "object" || !("messages" in body) || !Array.isArray(body.messages)) return false;
  return body.messages.some((value: unknown) => {
    if (!value || typeof value !== "object" || !("content" in value)) return false;
    if (typeof value.content === "string") return value.content.length > 0;
    return Array.isArray(value.content) && value.content.some((block: unknown) =>
      !!block && typeof block === "object" && "type" in block && block.type === "text" && "text" in block && typeof block.text === "string" && block.text.length > 0);
  });
}

function providerError(detail: string, status?: number, providerRetryAfterMs?: number, contextOverflow = false): LlmError {
  const message = detail || "Model stream error";
  const code = contextOverflow || isContextWindowExceededError(message) ? "CONTEXT_WINDOW_EXCEEDED"
    : status === 429 && /^concurrency allocated quota exceeded(?:[.!]?\s*please try again later[.!]?)?$/i.test(message.trim()) ? "RATE_LIMIT"
    : isQuotaExceededError(message) ? "QUOTA" : status === 429 ? "RATE_LIMIT"
    : status === 401 || status === 403 ? "AUTH" : status === 408 ? "TIMEOUT"
    : status && status >= 500 ? "SERVER" : status && status >= 400 ? "HTTP_ERROR" : "TRANSPORT";
  return new LlmError(message, code, { status, ...(providerRetryAfterMs !== undefined ? { providerRetryAfterMs } : {}) });
}

function finishReason(reason: LanguageModelV4FinishReason | undefined, hasTools: boolean): FinishReason | undefined {
  if (reason?.unified === "tool-calls" && hasTools) return { kind: "tool-calls" };
  if (reason?.unified === "stop" && !hasTools) return { kind: "stop" };
  if (reason?.unified === "length") return { kind: "max-tokens" };
  return undefined;
}

function closed(block: ContentBlock): ContentBlock {
  return block.type === "tool-call" && !block.arguments ? { ...block, arguments: "{}" } : block;
}

function tokenUsage(usage: LanguageModelV4Usage): TokenUsage | undefined {
  const input = usage.inputTokens;
  if (input.total === undefined && usage.outputTokens.total === undefined) return undefined;
  const uncached = input.noCache !== undefined && input.noCache >= 0 ? input.noCache : input.total ?? 0;
  return { inputTokens: uncached, outputTokens: usage.outputTokens.total ?? 0,
    ...(input.cacheRead !== undefined ? { cacheReadTokens: input.cacheRead } : {}),
    ...(input.cacheWrite !== undefined ? { cacheWriteTokens: input.cacheWrite } : {}) };
}

export function billingError(body: string | undefined, status?: number): LlmError | undefined {
  try {
    const error = JSON.parse(body ?? "").error;
    if (error?.code === "session_budget_reached" || error?.code === "model_price_unavailable")
      return new LlmError(typeof error.message === "string" ? error.message : error.code, error.code.toUpperCase(), { status });
  } catch {}
  return undefined;
}
