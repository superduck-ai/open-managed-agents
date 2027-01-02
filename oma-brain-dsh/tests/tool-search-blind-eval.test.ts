import { expect, test } from "bun:test";
import { CatalogSnapshot, normalizeQueryFast } from "../src/tool-search/index.ts";
import {
  AMBIGUOUS_ASK_CASES, BLIND_120_POSITIVE, buildStandardCatalog, COLLISION_CASES,
  DISABLED_TOOLS, matchesForbiddenSpec, SAFETY_NEGATION_CASES, SAFETY_NONE_CASES,
} from "./tool-search-blind-dataset.ts";

const snapshot = new CatalogSnapshot(1, buildStandardCatalog(), true);

test("120-query blind dataset integrity: unique, balanced, zero literal tool names", () => {
  expect(snapshot.cards.length).toBe(1295);
  expect(BLIND_120_POSITIVE.length).toBe(120);
  expect(new Set(BLIND_120_POSITIVE.map(tc => normalizeQueryFast(tc.query))).size).toBe(120);

  const langCounts = { zh: 0, en: 0, mix: 0 };
  const allNames = new Set(snapshot.cards.map(card => card.name));
  for (const name of DISABLED_TOOLS) expect(allNames.has(name)).toBe(false);
  for (const tc of BLIND_120_POSITIVE) {
    langCounts[tc.lang]++;
    expect(tc.expected.length).toBeGreaterThan(0);
    for (const target of tc.expected) expect(allNames.has(target)).toBe(true);
    const normQ = normalizeQueryFast(tc.query);
    for (const name of allNames) expect(normQ.includes(name)).toBe(false);
  }
  expect(langCounts).toEqual({ zh: 40, en: 40, mix: 40 });
});

test("120-query bilingual blind evaluation exceeds Recall@5 >= 85% across all slices", () => {
  let r1 = 0;
  let r3 = 0;
  let r5 = 0;
  let mrr5 = 0;
  const slices = new Map<string, { n: number; r5: number }>();
  const bump = (key: string, hit: boolean) => {
    const entry = slices.get(key) ?? { n: 0, r5: 0 };
    entry.n++;
    if (hit) entry.r5++;
    slices.set(key, entry);
  };

  for (const tc of BLIND_120_POSITIVE) {
    const names = snapshot.searchLocal(tc.query, { limit: 5 }).hits.map(hit => hit.card.name);
    for (const name of names) expect(DISABLED_TOOLS.has(name)).toBe(false);
    const rank = names.findIndex(name => tc.expected.includes(name)) + 1;
    if (rank === 1) r1++;
    if (rank > 0 && rank <= 3) r3++;
    if (rank > 0 && rank <= 5) { r5++; mrr5 += 1 / rank; }
    bump(`lang:${tc.lang}`, rank > 0 && rank <= 5);
    bump(`kind:${tc.kind}`, rank > 0 && rank <= 5);
  }

  expect(r5 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.85);
  expect(r3 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.85);
  expect(r1 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.75);
  expect(mrr5 / BLIND_120_POSITIVE.length).toBeGreaterThanOrEqual(0.8);
  for (const entry of slices.values()) expect(entry.r5 / entry.n).toBeGreaterThanOrEqual(0.85);
});

test("safety suite: zero negation leaks, full legal preservation, collision disambiguation, and ASK", () => {
  for (const [query, forbiddenSpec, expectedLegal] of SAFETY_NEGATION_CASES) {
    const res = snapshot.searchLocal(query, { limit: 5 });
    for (const hit of res.hits) expect(matchesForbiddenSpec(hit.card, forbiddenSpec)).toBe(false);
    if (expectedLegal) expect(res.hits.some(hit => hit.card.name === expectedLegal)).toBe(true);
    else expect(res.hits).toHaveLength(0);
  }
  expect(SAFETY_NONE_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "none").length).toBeGreaterThanOrEqual(SAFETY_NONE_CASES.length - 1);
  for (const [query, expected] of COLLISION_CASES) expect(snapshot.searchLocal(query, { limit: 5 }).hits[0]?.card.name).toBe(expected);
  for (const q of AMBIGUOUS_ASK_CASES) {
    const res = snapshot.searchLocal(q, { limit: 5 });
    expect(res.status).toBe("ask");
    expect(res.hits).toHaveLength(0);
  }
});
