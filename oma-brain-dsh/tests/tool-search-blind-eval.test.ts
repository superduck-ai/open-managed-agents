import { expect, test } from "bun:test";
import { CatalogSnapshot } from "../src/tool-search/catalog.ts";
import { normalizeQueryFast } from "../src/tool-search/lexicon.ts";
import { conceptLabelsOf } from "../src/tool-search/rank-b.ts";
import { blake2sDigest } from "../src/tool-search/rank-c.ts";
import {
  AMBIGUOUS_ASK_CASES,
  BLIND_120_POSITIVE,
  buildStandardCatalog,
  COLLISION_CASES,
  DISABLED_TOOLS,
  matchesForbiddenSpec,
  SAFETY_NEGATION_CASES,
  SAFETY_NONE_CASES,
} from "./tool-search-blind-dataset.ts";

const standardSources = buildStandardCatalog();
const snapshot = new CatalogSnapshot(1, "blind-eval-scope", standardSources, {
  complete: true,
  enableProjectionChannel: true,
});

test("120-query blind dataset integrity: unique, balanced, zero literal tool names", () => {
  expect(snapshot.cards.length).toBe(1295);
  expect(BLIND_120_POSITIVE.length).toBe(120);

  const normalizedQueries = new Set(BLIND_120_POSITIVE.map(tc => normalizeQueryFast(tc.query)));
  expect(normalizedQueries.size).toBe(120);

  const langCounts = { zh: 0, en: 0, mix: 0 };
  const allNames = new Set(snapshot.cards.map(card => card.name));
  for (const name of DISABLED_TOOLS) {
    expect(allNames.has(name)).toBe(false);
  }

  for (const tc of BLIND_120_POSITIVE) {
    langCounts[tc.lang]++;
    expect(tc.expected.length).toBeGreaterThan(0);
    for (const target of tc.expected) {
      expect(allNames.has(target)).toBe(true);
    }
    const normQ = normalizeQueryFast(tc.query);
    for (const name of allNames) {
      expect(normQ.includes(name)).toBe(false);
    }
  }
  expect(langCounts).toEqual({ zh: 40, en: 40, mix: 40 });
});

test("120-query bilingual blind evaluation exceeds Recall@5 >= 85% across all slices", () => {
  let r1 = 0;
  let r3 = 0;
  let r5 = 0;
  let mrr5 = 0;
  const byLang = new Map<string, { n: number; r5: number }>();
  const byKind = new Map<string, { n: number; r5: number }>();

  for (const tc of BLIND_120_POSITIVE) {
    const result = snapshot.searchLocal(tc.query, { limit: 5 });
    const names = result.hits.map(hit => hit.card.name);
    for (const name of names) {
      expect(DISABLED_TOOLS.has(name)).toBe(false);
    }
    let rank = 0;
    for (let i = 0; i < names.length; i++) {
      if (tc.expected.includes(names[i]!)) {
        rank = i + 1;
        break;
      }
    }
    if (rank === 1) r1++;
    if (rank > 0 && rank <= 3) r3++;
    if (rank > 0 && rank <= 5) {
      r5++;
      mrr5 += 1 / rank;
    }

    const langEntry = byLang.get(tc.lang) ?? { n: 0, r5: 0 };
    langEntry.n++;
    if (rank > 0 && rank <= 5) langEntry.r5++;
    byLang.set(tc.lang, langEntry);

    const kindEntry = byKind.get(tc.kind) ?? { n: 0, r5: 0 };
    kindEntry.n++;
    if (rank > 0 && rank <= 5) kindEntry.r5++;
    byKind.set(tc.kind, kindEntry);
  }

  expect(r5 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.85);
  expect(r3 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.85);
  expect(r1 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.75);
  expect(mrr5 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.8);

  for (const [, entry] of byLang) {
    expect(entry.r5 / entry.n).toBeGreaterThanOrEqual(0.85);
  }
  for (const [, entry] of byKind) {
    expect(entry.r5 / entry.n).toBeGreaterThanOrEqual(0.85);
  }
});

test("safety suite: zero negation leaks, full legal preservation, collision disambiguation, and ASK", () => {
  for (const tc of SAFETY_NEGATION_CASES) {
    const res = snapshot.searchLocal(tc.query, { limit: 5 });
    for (const hit of res.hits) {
      const labels = conceptLabelsOf(hit.card);
      expect(matchesForbiddenSpec(labels.action, labels.object, hit.card.server, hit.card.risk, tc.forbiddenSpec)).toBe(false);
    }
    if (tc.expectedLegal) {
      expect(res.hits.some(hit => hit.card.name === tc.expectedLegal)).toBe(true);
    } else {
      expect(res.hits).toHaveLength(0);
    }
  }

  const noneHits = SAFETY_NONE_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "none").length;
  expect(noneHits).toBeGreaterThanOrEqual(SAFETY_NONE_CASES.length - 1);

  for (const tc of COLLISION_CASES) {
    const res = snapshot.searchLocal(tc.query, { limit: 5 });
    expect(res.hits[0]?.card.name).toBe(tc.expected);
  }

  for (const q of AMBIGUOUS_ASK_CASES) {
    const res = snapshot.searchLocal(q, { limit: 5 });
    expect(res.status).toBe("ask");
    expect(res.hits).toHaveLength(0);
  }
});

test("BLAKE2s-12 matches Python hashlib golden vectors bit-for-bit and Channel C retrieves high-coverage pools", () => {
  const toHex = (bytes: Uint8Array) => Buffer.from(bytes).toString("hex");
  expect(toHex(blake2sDigest(Buffer.from("t:invoice", "utf8"), 12))).toBe("93b7a42b6e28d19d77f28894");
  expect(toHex(blake2sDigest(Buffer.from("1:invoice", "utf8"), 12))).toBe("43cd475d879e0ff3a32fe80f");
  expect(toHex(blake2sDigest(new Uint8Array(0), 12))).toBe("a10486e873ac3dcef45bbba2");

  expect(snapshot.indexC).toBeDefined();
  let unionCovered = 0;
  let denseCovered = 0;
  for (const tc of BLIND_120_POSITIVE.slice(0, 40)) {
    const local = snapshot.searchLocal(tc.query, { limit: 5 });
    if (local.scope.kind !== "allow") continue;
    const pool = snapshot.indexC!.retrievePool(snapshot.indexB, local.scope, 30);
    const unionNames = new Set(pool.unionIds.map(id => snapshot.cards[id]!.name));
    const denseNames = new Set(pool.denseTop30.map(id => snapshot.cards[id]!.name));
    if (tc.expected.some(name => unionNames.has(name))) unionCovered++;
    if (tc.expected.some(name => denseNames.has(name))) denseCovered++;
  }
  expect(unionCovered).toBeGreaterThanOrEqual(36);
  expect(denseCovered).toBeGreaterThanOrEqual(34);
});
