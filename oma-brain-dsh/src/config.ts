import { resolveHeartbeatOptions, type CcrHeartbeatOptions } from "./ccrv2/heartbeat.ts";

export class ConfigurationError extends Error {}

export const BRAIN_WORKER_LEASE_MS = 20_000;
const DEFAULT_HEARTBEAT_INTERVAL_MS = 6_000;
const DEFAULT_HEARTBEAT_TIMEOUT_MS = 5_000;

export function readCcrHeartbeatOptions(
  env: Record<string, string | undefined> = process.env,
): Required<CcrHeartbeatOptions> {
  const options: CcrHeartbeatOptions = {};
  const variables = {
    intervalMs: "OMA_CCR_HEARTBEAT_INTERVAL_MS",
    timeoutMs: "OMA_CCR_HEARTBEAT_TIMEOUT_MS",
    jitterFraction: "OMA_CCR_HEARTBEAT_JITTER_FRACTION",
    maxFailures: "OMA_CCR_HEARTBEAT_MAX_FAILURES",
    maxAuthFailures: "OMA_CCR_HEARTBEAT_MAX_AUTH_FAILURES",
  } as const;
  for (const key of Object.keys(variables) as (keyof typeof variables)[]) {
    const name = variables[key];
    const raw = env[name];
    if (raw === undefined) continue;
    if (!raw.trim() || !Number.isFinite(Number(raw)))
      throw new ConfigurationError(`${name} must be a finite number`);
    options[key] = Number(raw);
  }
  options.intervalMs ??= DEFAULT_HEARTBEAT_INTERVAL_MS;
  options.timeoutMs ??= DEFAULT_HEARTBEAT_TIMEOUT_MS;
  let resolved: Required<CcrHeartbeatOptions>;
  try {
    resolved = resolveHeartbeatOptions(options);
  } catch (error) {
    throw new ConfigurationError(error instanceof Error ? error.message : "Invalid CCRv2 heartbeat configuration");
  }
  if (resolved.intervalMs * (1 + resolved.jitterFraction) + resolved.timeoutMs >= BRAIN_WORKER_LEASE_MS)
    throw new ConfigurationError(`OMA_CCR_HEARTBEAT_INTERVAL_MS with jitter plus OMA_CCR_HEARTBEAT_TIMEOUT_MS must stay below the ${BRAIN_WORKER_LEASE_MS} ms worker lease`);
  return resolved;
}

export function readMaxActiveSessions(
  maxSessions: number,
  env: Record<string, string | undefined> = process.env,
): number {
  const raw = env.OMA_BRAIN_MAX_ACTIVE_SESSIONS;
  if (raw === undefined) return maxSessions;
  const value = raw.trim() ? Number(raw) : Number.NaN;
  if (!Number.isSafeInteger(value) || value < 1)
    throw new ConfigurationError("OMA_BRAIN_MAX_ACTIVE_SESSIONS must be a positive integer");
  return Math.min(maxSessions, value);
}

export function readBrainClaimOptions(
  env: Record<string, string | undefined> = process.env,
): { token: string; concurrency: number } {
  const token = env.OMA_BRAIN_CLAIM_TOKEN?.trim();
  if (!token) throw new ConfigurationError("OMA_BRAIN_CLAIM_TOKEN is required");
  const rawConcurrency = env.OMA_BRAIN_CLAIM_CONCURRENCY;
  const concurrency = rawConcurrency === undefined ? 4 : rawConcurrency.trim() ? Number(rawConcurrency) : Number.NaN;
  if (!Number.isSafeInteger(concurrency) || concurrency < 1 || concurrency > 32)
    throw new ConfigurationError("OMA_BRAIN_CLAIM_CONCURRENCY must be an integer from 1 through 32");
  return { token, concurrency };
}

export const DEFAULT_SHUTDOWN_DRAIN_MS = 20_000;
export const SHUTDOWN_SETTLE_MS = 5_000;
const MAX_SHUTDOWN_DRAIN_MS = 600_000;

export function readShutdownDrainMs(env: Record<string, string | undefined> = process.env): number {
  const raw = env.OMA_BRAIN_SHUTDOWN_DRAIN_MS;
  if (raw === undefined) return DEFAULT_SHUTDOWN_DRAIN_MS;
  const value = raw.trim() ? Number(raw) : Number.NaN;
  if (!Number.isSafeInteger(value) || value < 0 || value > MAX_SHUTDOWN_DRAIN_MS)
    throw new ConfigurationError(`OMA_BRAIN_SHUTDOWN_DRAIN_MS must be an integer from 0 through ${MAX_SHUTDOWN_DRAIN_MS}`);
  return value;
}

export function required(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}

const VALID_TOOL_SEARCH_MODES = new Set(["off", "shadow", "compact_skills", "messages_references", "responses_client"]);

export function readToolSearchMode(
  env: Record<string, string | undefined> = process.env,
): "off" | "shadow" | "compact_skills" | "messages_references" | "responses_client" {
  const raw = env.OMA_BRAIN_TOOL_SEARCH_MODE?.trim();
  if (!raw) return "off";
  if (!VALID_TOOL_SEARCH_MODES.has(raw)) {
    throw new ConfigurationError(`OMA_BRAIN_TOOL_SEARCH_MODE must be one of: ${[...VALID_TOOL_SEARCH_MODES].join(", ")}`);
  }
  return raw as "off" | "shadow" | "compact_skills" | "messages_references" | "responses_client";
}
