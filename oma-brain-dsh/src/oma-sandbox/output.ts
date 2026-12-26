import { isDeepStrictEqual } from "node:util";
import type { Payload } from "../json.ts";

export function normalizeSandboxResult(result: Payload, toolName: string): Payload {
  if (typeof result.structuredContent?.rawOutput === "string" || !Array.isArray(result.content)
    || result.content.some((block: Payload) => !block || block.type !== "text" || typeof block.text !== "string")) return result;
  const stdout = successfulBashOutput(result, toolName);
  if (stdout !== undefined) return { ...result, content: [{ type: "text", text: stdout }] };
  return stripBashSummaryBlocks(result, toolName);
}

function isBashExecutionSummary(data: Payload | undefined): data is Payload {
  return Boolean(data && typeof data.stdout === "string" && typeof data.status === "string" && data.status !== "");
}

function matchesExecutionSummary(text: string, data: Payload): boolean {
  try {
    return isDeepStrictEqual(JSON.parse(text), data);
  } catch {
    return false;
  }
}

function stripBashSummaryBlocks(result: Payload, toolName: string): Payload {
  const data = result.structuredContent;
  if (toolName !== "Bash" || result.content.length < 2 || !isBashExecutionSummary(data)) return result;
  const filtered: Payload[] = [];
  let removed = false;
  for (const block of result.content) {
    if (matchesExecutionSummary(block.text, data)) {
      removed = true;
      continue;
    }
    filtered.push({ ...block });
  }
  if (!removed || filtered.length === 0) return result;
  return { ...result, content: appendMissingBashDiagnostics(filtered, data) };
}

function appendMissingBashDiagnostics(blocks: Payload[], data: Payload): Payload[] {
  let combined = blocks.map((block) => block.text).join("\n");
  const additions: string[] = [];
  for (const msg of [data.error, data.stdout_error, data.stderr_error]) {
    if (typeof msg !== "string" || msg === "" || combined.includes(msg)) continue;
    const line = `[execution error: ${msg}]`;
    additions.push(line);
    combined = combined ? `${combined}\n${line}` : line;
  }
  if (additions.length === 0) return blocks;
  const last = blocks[blocks.length - 1]!;
  last.text = last.text ? `${last.text}\n${additions.join("\n")}` : additions.join("\n");
  return blocks;
}

function successfulBashOutput(result: Payload, toolName?: string): string | undefined {
  const data = result.structuredContent;
  if (toolName !== "Bash" || result.isError || !data || data.status !== "completed"
    || data.exit_code !== 0 || data.stderr !== "" || typeof data.stdout !== "string"
    || data.timed_out !== false || data.cancelled !== false
    || data.stdout_truncated !== false || data.stderr_truncated !== false
    || data.stdout_error || data.stderr_error || data.error)
    return undefined;
  const content = result.content;
  if (content.length !== 1 && content.length !== 2) return undefined;
  if (content[0].text !== data.stdout && !(data.stdout === "" && content[0].text === "(no output)"))
    return undefined;
  if (content.length === 2) {
    try {
      if (!isDeepStrictEqual(JSON.parse(content[1].text), data)) return undefined;
    } catch {
      return undefined;
    }
  }
  return data.stdout;
}
