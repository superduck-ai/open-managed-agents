import { workerDiagnostic } from "../ccrv2/diagnostics.ts";

export type SpanAttributeValue = string | number | boolean;

export interface SpanRecord {
  traceId: string;
  spanId: string;
  parentSpanId?: string;
  traceState?: string;
  name: string;
  startMs: number;
  endMs: number;
  attributes: Record<string, SpanAttributeValue | undefined>;
  status?: "ok" | "error";
}

export interface SpanExporterOptions {
  maxQueue?: number;
  maxQueueBytes?: number;
  maxBatch?: number;
  maxBatchBytes?: number;
  flushDelayMs?: number;
  requestTimeoutMs?: number;
  budget?: SpanByteBudget;
}

export interface SpanExporterStats {
  queuedCount: number;
  queuedBytes: number;
  inflightCount: number;
  inflightBytes: number;
  droppedCount: number;
}

const DEFAULT_MAX_QUEUE = 2048;
const DEFAULT_MAX_QUEUE_BYTES = 16 << 20;
const DEFAULT_MAX_BATCH = 256;
const DEFAULT_MAX_BATCH_BYTES = 8 << 20;
const DEFAULT_PROCESS_MAX_BYTES = 32 << 20;
const DEFAULT_FLUSH_DELAY_MS = 500;
const DEFAULT_REQUEST_TIMEOUT_MS = 2_000;
const ENVELOPE_PREFIX = '{"resourceSpans":[{"resource":{"attributes":[]},"scopeSpans":[{"scope":{"name":"oma.platform"},"spans":[';
const ENVELOPE_SUFFIX = "]}]}]}";
const ENVELOPE_BYTES = Buffer.byteLength(ENVELOPE_PREFIX) + Buffer.byteLength(ENVELOPE_SUFFIX);

export class SpanByteBudget {
  private used = 0;

  constructor(private readonly maxBytes: number) {}

  tryReserve(bytes: number): boolean {
    if (bytes < 0 || this.used + bytes > this.maxBytes) return false;
    this.used += bytes;
    return true;
  }

  release(bytes: number): void {
    this.used = Math.max(0, this.used - bytes);
  }

  usedBytes(): number {
    return this.used;
  }
}

const defaultProcessSpanBudget = new SpanByteBudget(DEFAULT_PROCESS_MAX_BYTES);

interface QueuedSpan {
  encoded: string;
  bytes: number;
}

function bytes64(hex: string): string {
  return Buffer.from(hex, "hex").toString("base64");
}

function nanos(ms: number): string {
  return (BigInt(Math.round(ms)) * 1_000_000n).toString();
}

function attributeValue(value: SpanAttributeValue): Record<string, unknown> {
  if (typeof value === "boolean") return { boolValue: value };
  if (typeof value === "number") return Number.isInteger(value) ? { intValue: String(value) } : { doubleValue: value };
  return { stringValue: value };
}

export function otlpSpan(span: SpanRecord): Record<string, unknown> {
  return {
    traceId: bytes64(span.traceId),
    spanId: bytes64(span.spanId),
    ...(span.parentSpanId ? { parentSpanId: bytes64(span.parentSpanId) } : {}),
    ...(span.traceState ? { traceState: span.traceState } : {}),
    name: span.name,
    kind: 1,
    startTimeUnixNano: nanos(span.startMs),
    endTimeUnixNano: nanos(Math.max(span.endMs, span.startMs)),
    attributes: Object.entries(span.attributes)
      .filter((entry): entry is [string, SpanAttributeValue] => entry[1] !== undefined && entry[1] !== "")
      .map(([key, value]) => ({ key, value: attributeValue(value) })),
    ...(span.status ? { status: { code: span.status === "ok" ? 1 : 2 } } : {}),
  };
}

export class SpanExporter {
  private readonly maxQueue: number;
  private readonly maxQueueBytes: number;
  private readonly maxBatch: number;
  private readonly maxBatchBytes: number;
  private readonly flushDelayMs: number;
  private readonly requestTimeoutMs: number;
  private readonly budget: SpanByteBudget;
  private queue: QueuedSpan[] = [];
  private queuedBytes = 0;
  private inflightCount = 0;
  private inflightBytes = 0;
  private droppedCount = 0;
  private lastDropLogAt = 0;
  private timer?: ReturnType<typeof setTimeout>;
  private draining?: Promise<void>;
  private activeAbort?: AbortController;
  private closed = false;
  private cancelled = false;

  constructor(
    private readonly url: string,
    private readonly token: () => string,
    private readonly fetcher: typeof fetch,
    private readonly sessionId: string,
    options?: SpanExporterOptions,
  ) {
    this.maxQueue = options?.maxQueue ?? DEFAULT_MAX_QUEUE;
    this.maxQueueBytes = options?.maxQueueBytes ?? DEFAULT_MAX_QUEUE_BYTES;
    this.maxBatch = options?.maxBatch ?? DEFAULT_MAX_BATCH;
    this.maxBatchBytes = options?.maxBatchBytes ?? DEFAULT_MAX_BATCH_BYTES;
    this.flushDelayMs = options?.flushDelayMs ?? DEFAULT_FLUSH_DELAY_MS;
    this.requestTimeoutMs = options?.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
    this.budget = options?.budget ?? defaultProcessSpanBudget;
  }

  stats(): SpanExporterStats {
    return {
      queuedCount: this.queue.length,
      queuedBytes: this.queuedBytes,
      inflightCount: this.inflightCount,
      inflightBytes: this.inflightBytes,
      droppedCount: this.droppedCount,
    };
  }

  add(span: SpanRecord): boolean {
    if (this.closed || this.cancelled) {
      this.droppedCount++;
      return false;
    }
    const encoded = JSON.stringify(otlpSpan(span));
    const bytes = Buffer.byteLength(encoded);
    if (
      bytes + ENVELOPE_BYTES > this.maxBatchBytes ||
      this.queue.length + this.inflightCount + 1 > this.maxQueue ||
      this.queuedBytes + this.inflightBytes + bytes > this.maxQueueBytes ||
      !this.budget.tryReserve(bytes)
    ) {
      this.droppedCount++;
      const now = Date.now();
      if (now - this.lastDropLogAt >= 5_000) {
        this.lastDropLogAt = now;
        workerDiagnostic("warn", "trace_export_queue_full", { session_id: this.sessionId, dropped_count: this.droppedCount });
      }
      return false;
    }
    this.queue.push({ encoded, bytes });
    this.queuedBytes += bytes;
    if (this.queue.length >= this.maxBatch || this.queuedBytes + ENVELOPE_BYTES >= this.maxBatchBytes) {
      void this.flush();
    } else if (!this.draining) {
      this.timer ??= setTimeout(() => {
        void this.flush();
      }, this.flushDelayMs);
    }
    return true;
  }

  flush(): Promise<void> {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    if (this.cancelled) return Promise.resolve();
    if (this.draining) return this.draining;
    if (this.queue.length === 0) return Promise.resolve();
    const run = this.drain().finally(() => {
      if (this.draining === run) this.draining = undefined;
      if (!this.cancelled && this.queue.length > 0 && !this.timer) {
        if (this.closed || this.queue.length >= this.maxBatch || this.queuedBytes + ENVELOPE_BYTES >= this.maxBatchBytes) {
          void this.flush();
        } else {
          this.timer = setTimeout(() => {
            void this.flush();
          }, this.flushDelayMs);
        }
      }
    });
    this.draining = run;
    return run;
  }

  async close(deadlineMs = 2_500): Promise<void> {
    this.closed = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    const pending = this.flush();
    let timedOut = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const deadline = new Promise<void>((resolve) => {
      timer = setTimeout(() => {
        timedOut = true;
        this.cancelPending();
        resolve();
      }, deadlineMs);
    });
    await Promise.race([pending, deadline]);
    clearTimeout(timer);
    if (timedOut) {
      this.cancelPending();
    }
  }

  private cancelPending(): void {
    this.cancelled = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    if (this.queue.length > 0) {
      const dropped = this.queue.length;
      const bytes = this.queuedBytes;
      this.queue = [];
      this.queuedBytes = 0;
      this.droppedCount += dropped;
      this.budget.release(bytes);
    }
    this.activeAbort?.abort();
  }

  private takeBatch(): { items: string[]; bytes: number } {
    let count = 0;
    let rawBytes = 0;
    let payloadBytes = ENVELOPE_BYTES;
    for (const item of this.queue) {
      const separatorBytes = count > 0 ? 1 : 0;
      if (count === this.maxBatch || (count > 0 && payloadBytes + separatorBytes + item.bytes > this.maxBatchBytes)) {
        break;
      }
      count++;
      rawBytes += item.bytes;
      payloadBytes += separatorBytes + item.bytes;
    }
    const spliced = this.queue.splice(0, count);
    this.queuedBytes -= rawBytes;
    return {
      items: spliced.map((entry) => entry.encoded),
      bytes: rawBytes,
    };
  }

  private async drain(): Promise<void> {
    while (!this.cancelled && this.queue.length > 0) {
      const batch = this.takeBatch();
      if (batch.items.length === 0) break;
      this.inflightCount += batch.items.length;
      this.inflightBytes += batch.bytes;
      let released = false;
      const release = () => {
        if (released) return;
        released = true;
        this.inflightCount -= batch.items.length;
        this.inflightBytes -= batch.bytes;
        this.budget.release(batch.bytes);
      };
      try {
        await this.send(batch.items);
      } finally {
        release();
      }
    }
  }

  private async send(batch: string[]): Promise<void> {
    if (this.cancelled) return;
    const body = `${ENVELOPE_PREFIX}${batch.join(",")}${ENVELOPE_SUFFIX}`;
    const abortController = new AbortController();
    this.activeAbort = abortController;
    const signal = AbortSignal.any([abortController.signal, AbortSignal.timeout(this.requestTimeoutMs)]);
    try {
      const response = await this.fetcher(this.url, {
        method: "POST",
        headers: { "Content-Type": "application/json", Authorization: `Bearer ${this.token()}` },
        body,
        signal,
      });
      if (!response.ok) workerDiagnostic("warn", "trace_export_failed", { session_id: this.sessionId, http_status: response.status });
      await response.body?.cancel();
    } catch {
      if (!this.cancelled) {
        workerDiagnostic("warn", "trace_export_failed", { session_id: this.sessionId });
      }
    } finally {
      if (this.activeAbort === abortController) {
        this.activeAbort = undefined;
      }
    }
  }
}
