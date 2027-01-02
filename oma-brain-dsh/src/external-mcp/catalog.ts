export const MAX_EXTERNAL_MCP_TOOLS_PER_SERVER = 256;
export const MAX_EXTERNAL_MCP_TOOL_NAME_BYTES = 128;
export const MAX_EXTERNAL_MCP_FULL_TOOL_NAME_BYTES = 128;
export const MAX_EXTERNAL_MCP_DESCRIPTION_BYTES = 8192;
export const MAX_EXTERNAL_MCP_SCHEMA_DEPTH = 16;
export const MAX_EXTERNAL_MCP_SCHEMA_NODES = 2048;
export const MAX_EXTERNAL_MCP_SCHEMA_BYTES = 32768;

const TOOL_NAME_PATTERN = /^[a-zA-Z0-9_-]+$/;
const FULL_TOOL_NAME_PATTERN = /^mcp__[a-zA-Z0-9_-]+$/;
const FORBIDDEN_KEYS = new Set(["__proto__", "constructor", "prototype"]);

export class InvalidExternalMcpCatalogError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "InvalidExternalMcpCatalogError";
  }
}

export function validateExternalMcpCatalog(prefix: string, tools: readonly unknown[]): void {
  if (!Array.isArray(tools))
    throw new InvalidExternalMcpCatalogError("External MCP tools list must be an array");
  if (tools.length > MAX_EXTERNAL_MCP_TOOLS_PER_SERVER)
    throw new InvalidExternalMcpCatalogError("External MCP server returned too many tools");
  const seenRemoteNames = new Set<string>();
  for (const rawTool of tools) {
    if (!rawTool || typeof rawTool !== "object" || Array.isArray(rawTool))
      throw new InvalidExternalMcpCatalogError("External MCP tool entry must be an object");
    const tool = rawTool as Record<string, unknown>;
    const remoteName = tool.name;
    if (
      typeof remoteName !== "string" ||
      remoteName.length === 0 ||
      Buffer.byteLength(remoteName, "utf8") > MAX_EXTERNAL_MCP_TOOL_NAME_BYTES ||
      !TOOL_NAME_PATTERN.test(remoteName) ||
      FORBIDDEN_KEYS.has(remoteName)
    )
      throw new InvalidExternalMcpCatalogError("Invalid external MCP tool name");
    if (seenRemoteNames.has(remoteName))
      throw new InvalidExternalMcpCatalogError("Duplicate external MCP tool name");
    seenRemoteNames.add(remoteName);
    const fullName = `mcp__${prefix}__${remoteName}`;
    if (
      Buffer.byteLength(fullName, "utf8") > MAX_EXTERNAL_MCP_FULL_TOOL_NAME_BYTES ||
      !FULL_TOOL_NAME_PATTERN.test(fullName)
    )
      throw new InvalidExternalMcpCatalogError("Invalid or oversized external MCP full tool name");
    if (tool.description !== undefined) {
      if (
        typeof tool.description !== "string" ||
        Buffer.byteLength(tool.description, "utf8") > MAX_EXTERNAL_MCP_DESCRIPTION_BYTES
      )
        throw new InvalidExternalMcpCatalogError("Invalid or oversized external MCP tool description");
    }
    validateExternalMcpSchema(tool.inputSchema);
  }
}

export function validateExternalMcpSchema(schema: unknown): void {
  if (!schema || typeof schema !== "object" || Array.isArray(schema))
    throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema must be an object");
  const root = schema as Record<string, unknown>;
  if (root.type !== "object")
    throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema must have type object");
  const stack: { value: unknown; depth: number }[] = [{ value: schema, depth: 0 }];
  let nodes = 0;
  while (stack.length > 0) {
    const current = stack.pop()!;
    nodes += 1;
    if (nodes > MAX_EXTERNAL_MCP_SCHEMA_NODES)
      throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema exceeds node limit");
    const { value, depth } = current;
    if (value === null || typeof value !== "object") continue;
    if (depth > MAX_EXTERNAL_MCP_SCHEMA_DEPTH)
      throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema exceeds maximum nesting depth");
    if (Array.isArray(value)) {
      for (const item of value) {
        if (nodes + stack.length >= MAX_EXTERNAL_MCP_SCHEMA_NODES)
          throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema exceeds node limit");
        stack.push({ value: item, depth: depth + 1 });
      }
      continue;
    }
    for (const key of Object.getOwnPropertyNames(value)) {
      if (FORBIDDEN_KEYS.has(key))
        throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema contains forbidden key");
      if (nodes + stack.length >= MAX_EXTERNAL_MCP_SCHEMA_NODES)
        throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema exceeds node limit");
      stack.push({ value: (value as Record<string, unknown>)[key], depth: depth + 1 });
    }
  }
  let serialized: string | undefined;
  try {
    serialized = JSON.stringify(schema);
  } catch {
    throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema is not JSON-serializable");
  }
  if (typeof serialized !== "string" || Buffer.byteLength(serialized, "utf8") > MAX_EXTERNAL_MCP_SCHEMA_BYTES)
    throw new InvalidExternalMcpCatalogError("External MCP tool inputSchema exceeds maximum size");
}
