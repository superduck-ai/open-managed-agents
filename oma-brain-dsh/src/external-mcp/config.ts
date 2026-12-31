import type { Payload } from "../json.ts";
import { PermanentAdmissionError } from "../claim.ts";
import { mcpServerPrefix } from "./server-name.ts";

function configObject(value: unknown, message: string): Payload {
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw new PermanentAdmissionError(message);
  return value as Payload;
}

export interface ExternalServer {
  name: string;
  prefix: string;
  type: "http" | "sse";
  url: URL;
  headers: Record<string, string>;
  disabledTools: Set<string>;
  interactiveOAuth: boolean;
}

export function externalServers(config: unknown): ExternalServer[] {
  if (config === undefined || config === null) return [];
  const document = configObject(config, "Invalid external MCP configuration");
  const servers =
    document.mcpServers === undefined ? {} : configObject(document.mcpServers, "Invalid external MCP servers configuration");
  const prefixes = new Set<string>();
  return Object.entries(servers).map(([name, value]) => {
    const server = configObject(value, `Invalid external MCP server configuration for ${name}`);
    const prefix = mcpServerPrefix(name);
    if (!/^[a-zA-Z0-9_-]+$/.test(prefix) || prefixes.has(prefix))
      throw new PermanentAdmissionError("Invalid or ambiguous external MCP server name");
    prefixes.add(prefix);
    if (!["http", "streamable-http", "sse"].includes(server.type))
      throw new PermanentAdmissionError(`Unsupported external MCP transport for ${name}`);
    if (typeof server.url !== "string")
      throw new PermanentAdmissionError(`Missing external MCP URL for ${name}`);
    let url: URL;
    try {
      url = new URL(server.url);
    } catch {
      throw new PermanentAdmissionError(`Invalid external MCP URL for ${name}`);
    }
    if (
      !["http:", "https:"].includes(url.protocol) ||
      url.username ||
      url.password ||
      url.hash
    )
      throw new PermanentAdmissionError(`Invalid external MCP URL for ${name}`);
    const headers = configObject(server.headers ?? {}, `Invalid external MCP headers for ${name}`);
    if (Object.values(headers).some((value) => typeof value !== "string"))
      throw new PermanentAdmissionError(`Invalid external MCP headers for ${name}`);
    const tools = server.tools ?? [];
    if (
      !Array.isArray(tools) ||
      tools.some(
        (tool) =>
          !tool ||
          typeof tool.name !== "string" ||
          (tool.enabled !== undefined && typeof tool.enabled !== "boolean"),
      )
    )
      throw new PermanentAdmissionError(`Invalid external MCP tool configuration for ${name}`);
    return {
      name,
      prefix,
      type: server.type === "sse" ? "sse" : "http",
      url,
      headers,
      interactiveOAuth: document.interactive_oauth === true,
      disabledTools: new Set(
        tools.filter((tool) => tool.enabled === false).map((tool) => tool.name),
      ),
    };
  });
}
