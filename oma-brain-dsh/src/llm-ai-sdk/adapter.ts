import type { LanguageModelV4StreamResult } from "@ai-sdk/provider";
import { LlmAdapter, type GenerateOptions, type LlmImageRequestPricing, type LlmResolvedModelInfo, type StreamChunk } from "@deepseek-ai/dsh-llm";
import { imagePricing } from "./images.ts";
import { callOptions } from "./prompt.ts";
import type { AiSdkAdapterOptions, AiSdkRoute } from "./route.ts";
import { AiSdkStream, modelError, type ModelErrorContext } from "./stream.ts";

export class AiSdkAdapter extends LlmAdapter {
  constructor(private readonly options: AiSdkAdapterOptions) { super(); }

  async resolveModel(provider: string, model: string): Promise<LlmResolvedModelInfo> {
    return this.options.modelInfo?.(provider, model) ?? { provider, id: model, name: model };
  }

  imageRequestPricing(provider: string, model: string): LlmImageRequestPricing {
    return imagePricing(this.options.imageInput?.(provider, model), this.options.modelInfo?.(provider, model).inputModalities?.includes("image") ?? false);
  }

  async *stream(request: GenerateOptions): AsyncIterable<StreamChunk> {
    request.signal?.throwIfAborted();
    const route = this.options.route(request);
    const context = modelErrorContext(request, route);
    let result: LanguageModelV4StreamResult;
    try {
      const normalized = this.options.history?.(request) ?? request;
      const projection = await this.options.prepareProjection?.(normalized, route);
      const build = () => callOptions(normalized, route, this.options.attachments, projection);
      const call = await (this.options.callScope ? this.options.callScope(request, build) : build());
      this.options.onCallStart?.(request);
      result = await route.model.doStream(call);
    } catch (error) { throw modelError(error, request.signal, context); }
    const body = result.request?.body;
    if (body && typeof body === "object") this.options.onRequestBody?.(request, body as Record<string, unknown>);
    const headers = result.response?.headers;
    const requestID = headers?.["request-id"] ?? headers?.["x-request-id"];
    if (requestID) this.options.onRequestID?.(request, requestID);
    yield* this.read(request, new AiSdkStream(route.replayFormat, requestID, context), result, context);
  }

  private async *read(
    request: GenerateOptions,
    stream: AiSdkStream,
    result: LanguageModelV4StreamResult,
    context: ModelErrorContext,
  ): AsyncIterable<StreamChunk> {
    const reader = result.stream.getReader();
    const cancel = () => { reader.cancel(request.signal?.reason).catch(() => undefined); };
    request.signal?.addEventListener("abort", cancel, { once: true });
    let messageID: string | undefined;
    try {
      for (let next = await reader.read(); !next.done; next = await reader.read()) {
        yield* stream.accept(next.value);
        if (stream.messageID && stream.messageID !== messageID) this.options.onMessageID?.(request, messageID = stream.messageID);
      }
      request.signal?.throwIfAborted();
      yield* stream.finish();
    } catch (error) {
      throw modelError(error, request.signal, context);
    } finally {
      request.signal?.removeEventListener("abort", cancel);
      cancel();
    }
  }
}

function modelErrorContext(request: GenerateOptions, route: AiSdkRoute): ModelErrorContext {
  const backend = route.replayFormat === "oma-messages-v1" ? "messages"
    : route.replayFormat === "oma-responses-v1" ? "responses"
    : route.replayFormat === "oma-chat-completions-v1" ? "chat_completions"
    : undefined;
  return {
    model: request.model,
    backend,
    reasoningEffort: typeof request.reasoningEffort === "string" ? request.reasoningEffort : undefined,
  };
}
