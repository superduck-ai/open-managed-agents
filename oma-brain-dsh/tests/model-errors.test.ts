import { expect, test } from "bun:test";
import { APICallError } from "@ai-sdk/provider";
import { LlmError } from "@deepseek-ai/dsh-llm";
import { modelError, UNSUPPORTED_EFFORT_CODE, type ModelErrorContext } from "../src/llm-ai-sdk/stream.ts";
import { turnOutcome } from "../src/ccrv2/session-output.ts";

const observedRangeError = "<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 260096]";

function requestError(message: string, requestBodyValues: unknown, statusCode = 400): APICallError {
  return new APICallError({ message, url: "http://model.test/v1/messages", requestBodyValues, statusCode,
    responseBody: JSON.stringify({ error: { code: "InvalidParameter", message, param: null, type: null } }) });
}

test("observed provider input range rejection triggers bounded context overflow recovery", () => {
  for (const content of ["nonempty input", [{ type: "text", text: "nonempty input" }]]) {
    const error = modelError(requestError(observedRangeError, { messages: [{ role: "user", content }] }));
    expect(error).toMatchObject({ code: "CONTEXT_WINDOW_EXCEEDED", message: observedRangeError });
  }
});

test("ambiguous lower bounds and unrelated provider validation remain ordinary HTTP errors", () => {
  for (const body of [undefined, {}, { messages: [] }, { messages: [{ content: "" }] },
    { messages: [{ content: [{ type: "text", text: "" }] }] }, { messages: [{ content: [{ type: "image" }] }] }]) {
    expect(modelError(requestError(observedRangeError, body))).toMatchObject({ code: "HTTP_ERROR" });
  }
  for (const message of ["Range of max_tokens should be [1, 32768]", "Invalid messages format",
    "<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 0]"]) {
    expect(modelError(requestError(message, { messages: [{ content: "nonempty" }] }))).toMatchObject({ code: "HTTP_ERROR" });
  }
  expect(modelError(requestError(observedRangeError, { messages: [{ content: "nonempty" }] }, 503))).toMatchObject({ code: "SERVER" });
});

function rawApiError(responseBody: string, statusCode = 400, message = "Bad Request"): APICallError {
  return new APICallError({ message, url: "http://model.test/v1/responses", requestBodyValues: {}, statusCode, responseBody });
}

test("unrelated, bare-container, and param-less 400/422 errors stay ordinary HTTP errors", () => {
  const responsesCtx: ModelErrorContext = { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "high" };
  const messagesCtx: ModelErrorContext = { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" };
  const nonEffortCases: Array<[APICallError, ModelErrorContext | undefined, string]> = [
    [rawApiError(JSON.stringify({ error: { message: "Invalid messages format" } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "temperature must be between 0 and 2", param: "temperature" } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Invalid format", param: "output_config" } }), 400), messagesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Invalid summary", param: "reasoning" } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ detail: [{ loc: ["body", "output_config"], msg: "Invalid format" }] }), 422), messagesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ detail: [{ loc: ["body", "reasoning"], msg: "Invalid summary" }] }), 422), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning.summary'.", param: "reasoning.summary" } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Extra inputs are not permitted", param: "body.tools.0.parameters.properties.reasoning.effort" } }), 422), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ detail: [{ loc: ["body", "tools", 0, "parameters", "properties", "reasoning", "effort"], msg: "Extra inputs are not permitted" }] }), 422), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: reasoning_effort", param: "reasoning_effort" } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "This model does not support effort." } }), 400), messagesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "output_config.effort: Input should be 'low' or 'high'" } }), 400), messagesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Reasoning effort 'high' is not supported with this model." } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: 'temperature' for reasoning models." } }), 400), responsesCtx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: reasoning_effort", param: "reasoning_effort" } }), 400), { model: "pro/gpt-6.3-astra-ptu", backend: "chat_completions" }, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: reasoning_effort", param: "reasoning_effort" } }), 503), responsesCtx, "SERVER"],
  ];
  for (const [error, errorContext, wantCode] of nonEffortCases) {
    expect(modelError(error, undefined, errorContext)).toMatchObject({ code: wantCode });
  }
});

test("exact structured 400 and 422 effort rejections produce safe actionable errors without leaking body or secrets", () => {
  const cases: Array<{ name: string; status: number; body: string; context: ModelErrorContext }> = [
    {
      name: "chat_completions reasoning_effort param",
      status: 400,
      body: JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning_effort' sk-secret-1", param: "reasoning_effort" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "chat_completions", reasoningEffort: "high" },
    },
    {
      name: "responses reasoning.effort param",
      status: 400,
      body: JSON.stringify({ error: { message: "Unsupported value 'max' for reasoning.effort sk-secret-2", param: "reasoning.effort" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "max" },
    },
    {
      name: "messages output_config.effort param",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", param: "output_config.effort", message: "Input should be 'low' or 'high' sk-secret-3" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "xhigh" },
    },
    {
      name: "messages body-prefixed output_config.effort param",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", param: "body.output_config.effort", message: "Unsupported effort sk-secret-4" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "generic effort param",
      status: 400,
      body: JSON.stringify({ error: { param: "effort", message: "Unsupported effort sk-secret-5" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "fastapi 422 detail loc",
      status: 422,
      body: JSON.stringify({ detail: [{ loc: ["body", "reasoning", "effort"], msg: "Extra inputs are not permitted sk-secret-6" }] }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "high" },
    },
  ];
  for (const tc of cases) {
    const result = modelError(rawApiError(tc.body, tc.status), undefined, tc.context) as LlmError;
    expect(result).toBeInstanceOf(LlmError);
    expect(result.code).toBe(UNSUPPORTED_EFFORT_CODE);
    expect(result.failure.status).toBe(tc.status);
    expect(result.message).toContain(tc.context.model!);
    expect(result.message).toContain(tc.context.backend!);
    expect(result.message).toContain(tc.context.reasoningEffort!);
    expect(result.message).toContain(`HTTP ${tc.status}`);
    expect(result.message).not.toContain("sk-secret");
    expect(turnOutcome({ kind: "error", error: result })).toEqual({ kind: "failed", text: result.message });
  }
});
