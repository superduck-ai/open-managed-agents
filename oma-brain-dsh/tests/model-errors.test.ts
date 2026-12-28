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

test("unrelated 400 and 422 errors are never misclassified as effort rejections", () => {
  const ctx: ModelErrorContext = { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "high" };
  const nonEffortCases: Array<[APICallError, ModelErrorContext | undefined, string]> = [
    [rawApiError(JSON.stringify({ error: { message: "Invalid messages format" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "temperature must be between 0 and 2", param: "temperature" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: 'temperature' for reasoning models." } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning.summary'." } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning.summary'.", param: "reasoning.summary" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "output_config.format: Extra inputs are not permitted" } }), 400), { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" }, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Invalid schema for function 'log': In context=('properties', 'effort'), 'type' is required." } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Extra inputs are not permitted", param: "body.tools.0.parameters.properties.reasoning.effort" } }), 422), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ detail: [{ loc: ["body", "tools", 0, "parameters", "properties", "reasoning", "effort"], msg: "Extra inputs are not permitted" }] }), 422), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Invalid reasoning encrypted content" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "reasoning item rs_123 not found" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "tools[0].input_schema: invalid property 'effort'", param: "tools" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "tools[0].input_schema: invalid effort value" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Your effort to parse JSON failed" } }), 400), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ detail: [{ loc: ["body", "temperature"], msg: "Input should be <= 2" }] }), 422), ctx, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: reasoning_effort", param: "reasoning_effort" } }), 400), { model: "pro/gpt-6.3-astra-ptu", backend: "chat_completions" }, "HTTP_ERROR"],
    [rawApiError(JSON.stringify({ error: { message: "Unsupported parameter: reasoning_effort", param: "reasoning_effort" } }), 503), ctx, "SERVER"],
  ];
  for (const [error, errorContext, wantCode] of nonEffortCases) {
    expect(modelError(error, undefined, errorContext)).toMatchObject({ code: wantCode });
  }
});

test("explicit 400 and 422 effort rejections produce safe actionable errors without leaking body or secrets", () => {
  const cases: Array<{ name: string; status: number; body: string; context: ModelErrorContext }> = [
    {
      name: "chat_completions param",
      status: 400,
      body: JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning_effort' sk-secret-1", param: "reasoning_effort" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "chat_completions", reasoningEffort: "high" },
    },
    {
      name: "responses nested param",
      status: 400,
      body: JSON.stringify({ error: { message: "Unsupported value 'max' for reasoning.effort sk-secret-2", param: "reasoning.effort" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "max" },
    },
    {
      name: "responses container param",
      status: 400,
      body: JSON.stringify({ error: { message: "Unsupported parameter: 'reasoning' is not supported sk-secret-3", param: "reasoning" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "high" },
    },
    {
      name: "messages output_config.effort text",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "output_config.effort: Input should be 'low' or 'high' sk-secret-4" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "xhigh" },
    },
    {
      name: "messages effort parameter phrase",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "This model does not support the effort parameter. sk-secret-5" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "messages param-less direct effort rejection",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "This model does not support effort. sk-secret-7" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "messages param-less quoted effort parameter rejection",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "The 'effort' parameter is not supported by this model. sk-secret-9" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "messages param-less quoted effort rejection",
      status: 400,
      body: JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "This model does not support 'effort'. sk-secret-10" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "messages", reasoningEffort: "high" },
    },
    {
      name: "responses param-less reasoning effort value rejection",
      status: 400,
      body: JSON.stringify({ error: { type: "invalid_request_error", message: "Reasoning effort 'high' is not supported with this model. sk-secret-8" } }),
      context: { model: "pro/gpt-6.3-astra-ptu", backend: "responses", reasoningEffort: "high" },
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
