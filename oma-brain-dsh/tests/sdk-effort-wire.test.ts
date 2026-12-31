import { expect, test } from "bun:test";
import { createAnthropic } from "@ai-sdk/anthropic";
import { createOpenAI } from "@ai-sdk/openai";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import type { AiSdkRoute } from "../src/llm-ai-sdk/route.ts";
import { callOptions } from "../src/llm-ai-sdk/prompt.ts";
import { responsesFetch } from "../src/responses-effort.ts";

type Backend = "messages" | "chat_completions" | "responses";

test("installed SDKs send the selected effort on the protocol field", async () => {
  const glmMessages = await postedBody("messages", "glm-5.3-flash", "low");
  expect(glmMessages.output_config).toEqual({ effort: "low" });
  expect(glmMessages.thinking).toBeUndefined();

  const claudeMessages = await postedBody("messages", "claude-sonnet-4-6", "xhigh");
  expect(claudeMessages.thinking).toBeUndefined();
  expect(claudeMessages.output_config).toEqual({ effort: "xhigh" });

  const glmResponses = await postedBody("responses", "glm-5.3-flash", "low", 0.2);
  expect(glmResponses.model).toBe("glm-5.3-flash");
  expect(glmResponses.reasoning).toEqual({ effort: "low" });
  expect(glmResponses.temperature).toBe(0.2);
  expect(JSON.stringify(glmResponses.input)).toContain('"role":"system"');
  expect(JSON.stringify(glmResponses.input)).not.toContain('"role":"developer"');

  const gptResponses = await postedBody("responses", "gpt-5.4", "low");
  expect(gptResponses.reasoning).toMatchObject({ effort: "low" });

  const glmChat = await postedBody("chat_completions", "glm-5.3-flash", "low");
  expect(glmChat.reasoning_effort).toBe("low");
});

test("uncataloged model serializes high effort on all three protocols and omits effort when unset", async () => {
  const modelId = "pro/gpt-6.3-astra-ptu";

  const messagesWithEffort = await postedBody("messages", modelId, "high");
  expect(messagesWithEffort.output_config).toEqual({ effort: "high" });
  const messagesWithoutEffort = await postedBody("messages", modelId, undefined);
  expect(messagesWithoutEffort.output_config).toBeUndefined();

  const chatWithEffort = await postedBody("chat_completions", modelId, "high");
  expect(chatWithEffort.reasoning_effort).toBe("high");
  const chatWithoutEffort = await postedBody("chat_completions", modelId, undefined);
  expect(chatWithoutEffort.reasoning_effort).toBeUndefined();

  const responsesWithEffort = await postedBody("responses", modelId, "high");
  expect(responsesWithEffort.reasoning).toEqual({ effort: "high" });
  const responsesWithoutEffort = await postedBody("responses", modelId, undefined);
  expect(responsesWithoutEffort.reasoning).toBeUndefined();
});

async function postedBody(backend: Backend, modelId: string, effort: string | undefined, temperature?: number): Promise<Record<string, unknown>> {
  let body: Record<string, unknown> | undefined;
  const fetchImpl = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = typeof init?.body === "string" ? init.body : input instanceof Request ? await input.clone().text() : "";
    body = JSON.parse(raw) as Record<string, unknown>;
    return Response.json({ error: { message: "captured", type: "invalid_request_error" } }, { status: 400 });
  }) as typeof fetch;
  const model = languageModel(backend, modelId, fetchImpl, effort);
  const call = await callOptions({
    model: modelId,
    messages: [
      { role: "system", content: [{ type: "text", text: "stay" }] },
      { role: "user", content: [{ type: "text", text: "ok" }] },
    ],
    ...(effort === undefined ? {} : { reasoningEffort: effort }),
    ...(temperature === undefined ? {} : { temperature }),
  } as unknown as GenerateOptions, route(backend, model));
  try {
    const result = await model.doStream(call);
    await result.stream.cancel();
  } catch {
  }
  if (!body) throw new Error(`${backend} ${modelId} did not post a JSON body`);
  return body;
}

function languageModel(backend: Backend, modelId: string, fetchImpl: typeof fetch, effort: string | undefined) {
  if (backend === "messages") return createAnthropic({ baseURL: "http://model.test/v1", authToken: "test", fetch: fetchImpl })(modelId);
  if (backend === "responses") return createOpenAI({ baseURL: "http://model.test/v1", apiKey: "test", fetch: responsesFetch(fetchImpl, effort) }).responses(modelId);
  return createOpenAICompatible({
    name: "oma",
    baseURL: "http://model.test/v1",
    apiKey: "test",
    fetch: fetchImpl,
    transformRequestBody: ({ max_tokens: maxTokens, ...rest }) => maxTokens === undefined ? rest : { ...rest, max_completion_tokens: maxTokens },
  })(modelId);
}

function route(backend: Backend, model: ReturnType<typeof languageModel>): AiSdkRoute {
  return {
    model,
    replayFormat: backend === "messages" ? "oma-messages-v1" : backend === "responses" ? "oma-responses-v1" : "oma-chat-completions-v1",
    maxOutputTokens: 32_768,
    ...(backend === "messages" ? { providerOptions: { anthropic: { toolStreaming: false } } } : {}),
    ...(backend === "responses" ? { providerOptions: { openai: { store: false } } } : {}),
  };
}
