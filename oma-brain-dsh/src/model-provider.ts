import { createOpenAI } from "@ai-sdk/openai";
import { createAnthropic } from "@ai-sdk/anthropic";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { IMAGE_OFFLOAD_REQUIRED_CODE, LlmError, type GenerateOptions } from "@deepseek-ai/dsh-llm";
import type { OmaApi } from "./api.ts";
import type { Assignment } from "./assignment.ts";
import { DEFAULT_MAX_OUTPUT_TOKENS, MAX_MESSAGES_REQUEST_BODY_BYTES } from "./model-defaults.ts";
import { automaticOutputTokens } from "./model-configs.ts";
import { normalizeChatReasoning } from "./chat-reasoning.ts";
import { responsesFetch } from "./responses-effort.ts";
import type { AiSdkRoute } from "./llm-ai-sdk/index.ts";
import { isBudgetRejection, waitForModelBudget } from "./model-budget.ts";
import { traceHeaders } from "./observability/trace-context.ts";

type ModelBackend = "messages" | "chat_completions" | "responses";

const MODEL_IDLE_TIMEOUT_MS = 300_000;

export function modelSessionID(options: GenerateOptions): string {
  if (!options.sessionId) throw new LlmError("Model request has no session identity", "INVALID_ARGS");
  return String(options.sessionId);
}

export function omaRoute(api: OmaApi, options: GenerateOptions): AiSdkRoute {
  const sessionId = modelSessionID(options);
  const assignment = api.assignment(api.modelSessions.get(sessionId) ?? sessionId);
  const model = assignment.launch.models?.[options.model];
  const imageInput = model?.image_input;
  const maxOutputTokensLimit = options.purpose === "compaction" ? model?.max_output_tokens ?? DEFAULT_MAX_OUTPUT_TOKENS : undefined;
  const output = maxOutputTokensLimit ?? automaticOutputTokens(model);
  const backend = modelBackend(assignment, options.model);
  const root = `${api.base.replace(/\/$/, "")}/v1`;
  const agentID = sessionId === assignment.session_id ? undefined : sessionId;
  const extraHeaders = { ...(options.purpose ? { "X-OMA-Model-Purpose": options.purpose } : {}), ...traceHeaders(assignment.trace_parent), ...(agentID ? { "X-Claude-Code-Agent-Id": agentID } : {}) };
  if (backend === "messages") {
    const fetcher = proxyFetch(api, assignment, `${root}/messages`, extraHeaders, undefined, options);
    return { model: createAnthropic({ baseURL: root, authToken: assignment.model_token, fetch: fetcher })(options.model),
      imageInput, maxRequestBodyBytes: MAX_MESSAGES_REQUEST_BODY_BYTES, replayFormat: "oma-messages-v1", signedReasoning: true, maxOutputTokens: output, maxOutputTokensLimit,
      providerOptions: { anthropic: { toolStreaming: false } } };
  }
  if (backend === "responses") {
    const transport = proxyFetch(api, assignment, `${root}/responses`, extraHeaders, undefined, options);
    const fetcher = responsesFetch(transport, options.reasoningEffort);
    return { model: createOpenAI({ baseURL: root, apiKey: assignment.model_token, fetch: fetcher }).responses(options.model),
      imageInput, maxRequestBodyBytes: MAX_MESSAGES_REQUEST_BODY_BYTES, maxOutputTokens: output, maxOutputTokensLimit,
      toolImagesAsUser: true, replayFormat: "oma-responses-v1", providerOptions: { openai: { store: false } } };
  }
  const fetcher = proxyFetch(api, assignment, `${root}/chat/completions`, extraHeaders, normalizeChatReasoning, options);
  return { model: createOpenAICompatible({ name: "oma", baseURL: root, apiKey: assignment.model_token, includeUsage: true,
    fetch: fetcher, transformRequestBody: chatRequestBody })(options.model), imageInput, maxRequestBodyBytes: MAX_MESSAGES_REQUEST_BODY_BYTES, maxOutputTokens: output, maxOutputTokensLimit, toolImagesAsUser: true, replayFormat: "oma-chat-completions-v1" };
}

function modelBackend(assignment: Assignment, model: string): ModelBackend {
  const backend = assignment.launch.models ? assignment.launch.models[model]?.api_backend : "messages";
  if (backend !== "messages" && backend !== "chat_completions" && backend !== "responses")
    throw new LlmError("Model API backend is unavailable; reload the session configuration", "INVALID_ARGS");
  return backend;
}

function chatRequestBody({ max_tokens: maxTokens, ...body }: Record<string, any>): Record<string, any> {
  return maxTokens === undefined ? body : { ...body, max_completion_tokens: maxTokens };
}

function proxyFetch(api: OmaApi, assignment: Assignment, endpoint: string, extraHeaders: Record<string, string>,
  response: (value: Response) => Response = (value) => value, options?: GenerateOptions): typeof fetch {
  return (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url !== endpoint || init?.method !== "POST")
      throw new LlmError("Model request must use the OMA proxy endpoint", "INVALID_ARGS");
    if (typeof init.body === "string" && Buffer.byteLength(init.body) > MAX_MESSAGES_REQUEST_BODY_BYTES) {
      const retainedImages = options?.messages.flatMap(message => message.content).filter(block => block.type === "image" && !block.offloaded).length ?? 0;
      if (retainedImages > 0) throw new LlmError("Serialized model request exceeds the proxy limit", IMAGE_OFFLOAD_REQUIRED_CODE, { offloadImages: 1 });
      throw new LlmError("Serialized model request exceeds the proxy limit", "INVALID_ARGS");
    }
    const headers = new Headers(init.headers);
    headers.delete("x-api-key");
    for (const [name, value] of Object.entries(extraHeaders)) headers.set(name, value);
    for (;;) {
      const idle = new IdleTimeout(MODEL_IDLE_TIMEOUT_MS);
      try {
        const result = await api.fetcher(endpoint, { method: "POST", headers, body: init.body, redirect: "error",
          signal: init.signal ? AbortSignal.any([init.signal, idle.signal]) : idle.signal });
        if (!isBudgetRejection(result)) return response(idle.watch(result));
        await result.body?.cancel();
      } catch (error) {
        idle.clear();
        throw error;
      }
      idle.clear();
      await waitForModelBudget(api, assignment, init.signal ?? undefined);
    }
  }) as typeof fetch;
}

export class IdleTimeout {
  private readonly controller = new AbortController();
  private timer?: ReturnType<typeof setTimeout>;

  constructor(private readonly ms: number) {
    this.touch();
  }

  get signal(): AbortSignal {
    return this.controller.signal;
  }

  touch(): void {
    clearTimeout(this.timer);
    this.timer = setTimeout(() => {
      this.controller.abort(new DOMException(`Model response idle for ${this.ms} ms`, "TimeoutError"));
    }, this.ms);
  }

  clear(): void {
    clearTimeout(this.timer);
  }

  watch(response: Response): Response {
    if (!response.body) {
      this.clear();
      return response;
    }
    this.touch();
    const reader = response.body.getReader();
    const body = new ReadableStream<Uint8Array>({
      pull: async (controller) => {
        try {
          const next = await reader.read();
          if (next.done) {
            this.clear();
            controller.close();
            return;
          }
          this.touch();
          controller.enqueue(next.value);
        } catch (error) {
          this.clear();
          controller.error(error);
        }
      },
      cancel: (reason) => {
        this.clear();
        return reader.cancel(reason);
      },
    });
    return new Response(body, { status: response.status, statusText: response.statusText, headers: response.headers });
  }
}
