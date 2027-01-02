import { buildCapabilityCard, sha256Hex, type CapabilityCard, type CapabilitySource } from "./cards.ts";
import { LocalCapabilityIndex, type LocalSearchOptions, type LocalSearchResult } from "./rank-b.ts";

export interface CatalogScopeKey {
  readonly scopeId: string;
  readonly sessionId: string;
  readonly ownerThreadId: string;
  readonly agentId: string;
  readonly grantRevision: string;
}

export function compareUtf8Bytes(left: string, right: string): number {
  if (left === right) return 0;
  return Buffer.compare(Buffer.from(left, "utf8"), Buffer.from(right, "utf8"));
}

export class CatalogSnapshot {
  readonly generation: number;
  readonly complete: boolean;
  readonly cards: readonly CapabilityCard[];
  readonly indexB: LocalCapabilityIndex;
  readonly validNames: ReadonlySet<string>;
  readonly byName: ReadonlyMap<string, CapabilityCard>;
  readonly catalogDigest: string;
  readonly buildMs: number;

  constructor(
    generation: number,
    _scopeKey: string,
    sources: readonly CapabilitySource[],
    options: { readonly complete?: boolean } = {},
  ) {
    const startNs = Bun.nanoseconds();
    this.generation = generation;
    this.complete = options.complete ?? true;

    const sorted = [...sources].sort((a, b) => compareUtf8Bytes(a.name, b.name));
    const seen = new Set<string>();
    const cards: CapabilityCard[] = [];
    for (const source of sorted) {
      if (seen.has(source.name)) throw new Error(`Duplicate capability name in catalog: ${source.name}`);
      seen.add(source.name);
      cards.push(buildCapabilityCard(source, cards.length));
    }

    this.cards = cards;
    this.byName = new Map(cards.map(card => [card.name, card]));
    this.validNames = new Set(
      cards.filter(card => card.enabled && (card.kind === "mcp" || card.modelInvocable)).map(card => card.name),
    );
    this.catalogDigest = sha256Hex(
      cards.map(c => `${c.kind}:${c.name}:${c.server}:${c.description}:${c.enabled ? 1 : 0}:${c.modelInvocable ? 1 : 0}`).join("\n"),
    );
    this.indexB = new LocalCapabilityIndex(cards);
    this.buildMs = (Bun.nanoseconds() - startNs) / 1e6;
  }

  searchLocal(query: string, options?: LocalSearchOptions): LocalSearchResult {
    return this.indexB.search(query, options);
  }
}

export class ScopedCatalogStore {
  private current?: CatalogSnapshot;
  private latestGeneration = 0;

  get snapshot(): CatalogSnapshot | undefined {
    return this.current;
  }

  commitStaging(sources: readonly CapabilitySource[], complete = true): CatalogSnapshot {
    const nextGen = this.latestGeneration + 1;
    const next = new CatalogSnapshot(nextGen, "", sources, { complete });
    if (this.current && this.current.catalogDigest === next.catalogDigest && this.current.complete === next.complete) {
      return this.current;
    }
    this.latestGeneration = nextGen;
    this.current = next;
    return next;
  }

  invalidate(): void {
    this.latestGeneration++;
    this.current = undefined;
  }
}
