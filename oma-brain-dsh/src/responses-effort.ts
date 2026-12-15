import { isModelEffort } from "./model-configs.ts";

export function responsesFetch(fetchImpl: typeof fetch, effort: unknown): typeof fetch {
  return (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (typeof init?.body !== "string") return fetchImpl(input, init);
    return fetchImpl(input, { ...init, body: responsesRequestBody(init.body, effort) });
  }) as typeof fetch;
}

export function responsesRequestBody(body: string, effort: unknown): string {
  if (!isModelEffort(effort)) return body;
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return body;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return body;
  const record = parsed as Record<string, unknown>;
  const reasoning = record.reasoning;
  if (reasoning === undefined) return JSON.stringify({ ...record, reasoning: { effort } });
  if (!reasoning || typeof reasoning !== "object" || Array.isArray(reasoning)) return body;
  const fields = reasoning as Record<string, unknown>;
  if (fields.effort !== undefined) return body;
  return JSON.stringify({ ...record, reasoning: { ...fields, effort } });
}
