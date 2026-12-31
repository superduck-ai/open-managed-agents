import { expect, test } from "bun:test";
import { responsesRequestBody } from "../src/responses-effort.ts";

test("responses requests gain a missing effort and keep an effort the SDK already wrote", () => {
  const added = JSON.parse(responsesRequestBody(JSON.stringify({ model: "glm", temperature: 0.2 }), "low"));
  expect(added).toEqual({ model: "glm", temperature: 0.2, reasoning: { effort: "low" } });

  const kept = responsesRequestBody(JSON.stringify({ reasoning: { effort: "high", summary: "detailed" }, temperature: 1 }), "low");
  expect(JSON.parse(kept)).toEqual({ reasoning: { effort: "high", summary: "detailed" }, temperature: 1 });

  expect(responsesRequestBody("{", "low")).toBe("{");
  expect(responsesRequestBody(JSON.stringify({ model: "glm" }), "turbo")).toBe(JSON.stringify({ model: "glm" }));
});
