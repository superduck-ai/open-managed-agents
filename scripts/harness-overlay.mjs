import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";

export const refundMutation = [
  "cloud_harness_turns",
  "parked = locked.BudgetReachedAt != nil",
  "parked = locked.BudgetReachedAt != nil\nif !parked { _, err := mapper.ReleaseTurn(ctx, lease); if err != nil { return err }; return mapper.RevokeModelLease(ctx, lease) }",
];

export function overlayFor(dir, variant, file, before, after) {
  const source = resolve("internal/db/" + file + ".go");
  const body = readFileSync(source, "utf8");
  assert.equal(body.split(before).length, 2, "mutation anchor drift: " + file);
  const replacement = resolve(dir, variant + ".go");
  writeFileSync(replacement, body.replace(before, after));
  const overlay = resolve(dir, variant + ".json");
  writeFileSync(
    overlay,
    JSON.stringify({ Replace: { [source]: replacement } }),
  );
  return overlay;
}
