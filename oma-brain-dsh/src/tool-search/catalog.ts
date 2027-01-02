import { buildCapabilityCard, CARD_SCHEMA_VERSION, sha256Hex, type CapabilityCard, type CapabilitySource } from "./cards.ts";
import { LEXICON_VERSION } from "./lexicon.ts";
import { LocalCapabilityIndex, type LocalSearchOptions, type LocalSearchResult } from "./rank-b.ts";
import { ProjectionChannelIndex } from "./rank-c.ts";

export interface CatalogScopeKey {
  readonly scopeId: string;
  readonly sessionId: string;
  readonly ownerThreadId: string;
  readonly agentId: string;
  readonly grantRevision: string;
}

export interface CatalogBuildOptions {
  readonly complete?: boolean;
  readonly enableProjectionChannel?: boolean;
}

export function serializeCatalogScopeKey(key: CatalogScopeKey): string {
  if (!key.scopeId || !key.sessionId || !key.ownerThreadId) return "";
  return `${key.scopeId}\0${key.sessionId}\0${key.ownerThreadId}\0${key.agentId}\0${key.grantRevision}\0${LEXICON_VERSION}\0${CARD_SCHEMA_VERSION}`;
}

export function compareUtf8Bytes(left: string, right: string): number {
  if (left === right) return 0;
  return Buffer.compare(Buffer.from(left, "utf8"), Buffer.from(right, "utf8"));
}

export class CatalogSnapshot {
  readonly generation: number;
  readonly scopeKey: string;
  readonly complete: boolean;
  readonly cards: readonly CapabilityCard[];
  readonly indexB: LocalCapabilityIndex;
  readonly indexC?: ProjectionChannelIndex;
  readonly validNames: ReadonlySet<string>;
  readonly byName: ReadonlyMap<string, CapabilityCard>;
  readonly catalogDigest: string;
  readonly buildMs: number;

  constructor(
    generation: number,
    scopeKey: string,
    sources: readonly CapabilitySource[],
    options: CatalogBuildOptions = {},
  ) {
    const startNs = Bun.nanoseconds();
    this.generation = generation;
    this.scopeKey = scopeKey;
    this.complete = options.complete ?? true;

    const sortedSources = [...sources].sort((a, b) => compareUtf8Bytes(a.name, b.name));
    const seenNames = new Set<string>();
    const cards: CapabilityCard[] = [];
    for (const source of sortedSources) {
      if (seenNames.has(source.name)) {
        throw new Error(`Duplicate capability name in catalog: ${source.name}`);
      }
      seenNames.add(source.name);
      cards.push(buildCapabilityCard(source, cards.length));
    }

    this.cards = cards;
    this.byName = new Map(cards.map(card => [card.name, card]));
    this.validNames = new Set(
      cards.filter(card => card.enabled && (card.kind === "mcp" || card.modelInvocable)).map(card => card.name),
    );
    this.catalogDigest = sha256Hex(cards.map(card => `${card.name}:${card.identityDigest}:${card.enabled ? 1 : 0}`).join("\n"));
    this.indexB = new LocalCapabilityIndex(cards);
    if (options.enableProjectionChannel) {
      this.indexC = new ProjectionChannelIndex(cards);
    }
    this.buildMs = (Bun.nanoseconds() - startNs) / 1e6;
  }

  searchLocal(query: string, options?: LocalSearchOptions): LocalSearchResult {
    return this.indexB.search(query, options);
  }
}

export class ScopedCatalogStore {
  private current?: CatalogSnapshot;
  private latestGeneration = 0;
  private pendingBuildGeneration = 0;
  private readonly scopeKey: string;

  constructor(scope: CatalogScopeKey) {
    this.scopeKey = serializeCatalogScopeKey(scope);
  }

  get snapshot(): CatalogSnapshot | undefined {
    return this.current;
  }

  get generation(): number {
    return this.latestGeneration;
  }

  get hasReusableScope(): boolean {
    return this.scopeKey.length > 0;
  }

  commitStaging(
    sources: readonly CapabilitySource[],
    options: CatalogBuildOptions = {},
    expectedBuildGeneration?: number,
  ): CatalogSnapshot | undefined {
    const targetGen = expectedBuildGeneration ?? ++this.pendingBuildGeneration;
    if (targetGen < this.latestGeneration) return undefined;
    const next = new CatalogSnapshot(targetGen, this.scopeKey, sources, options);
    if (this.current && this.current.catalogDigest === next.catalogDigest && this.current.complete === next.complete) {
      return this.current;
    }
    if (targetGen < this.latestGeneration) return undefined;
    this.latestGeneration = targetGen;
    this.current = next;
    return next;
  }

  beginStagingGeneration(): number {
    return ++this.pendingBuildGeneration;
  }

  invalidate(): void {
    this.latestGeneration = ++this.pendingBuildGeneration;
    this.current = undefined;
  }
}
