import { expect, spyOn, test } from "bun:test";
import { SessionCapacity, type CapacityMember } from "../src/capacity.ts";
import { CapacityExhaustedError } from "../src/claim.ts";
import { readMaxActiveSessions } from "../src/config.ts";

function harness(maxSessions: number, members: CapacityMember[], maxActiveSessions?: number) {
  const sessions = new Map(members.map((member) => [member.id, member]));
  const retiring = new Map<string, true>();
  const evicted: string[] = [];
  const capacity = new SessionCapacity(maxSessions, sessions, retiring, (session) => {
    evicted.push(session.id);
    retiring.set(session.id, true);
  }, maxActiveSessions);
  const finishRetire = () => {
    for (const id of retiring.keys()) sessions.delete(id);
    retiring.clear();
  };
  return { sessions, retiring, evicted, capacity, finishRetire };
}

test("rejects admission when every session is busy", () => {
  const { capacity, evicted } = harness(1, [{ id: "busy", busy: true, lastIdle: 0 }]);
  expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
  expect(evicted).toEqual([]);
  expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
});

test("an unset active limit admits all one thousand configured protected sessions", () => {
  const { capacity, sessions, evicted } = harness(1000, [], readMaxActiveSessions(1000, {}));
  const protectedUntil = Date.now() + 15_000;
  for (let index = 0; index < 1000; index++) {
    const release = capacity.reserve();
    const id = `session-${index}`;
    sessions.set(id, { id, busy: false, lastIdle: 0, awaitingInboundUntil: protectedUntil });
    release();
  }
  expect(sessions.size).toBe(1000);
  expect(capacity.available()).toBe(0);
  expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
  expect(evicted).toEqual([]);
});

test("concurrent admissions evict distinct idle sessions and never exceed capacity", () => {
  const { sessions, evicted, capacity, finishRetire } = harness(2, [
    { id: "A", busy: false, lastIdle: 1 },
    { id: "B", busy: false, lastIdle: 2 },
  ]);
  const releaseC = capacity.reserve();
  const releaseD = capacity.reserve();
  expect(evicted).toEqual(["A", "B"]);
  finishRetire();
  sessions.set("C", { id: "C", busy: false, lastIdle: 3 });
  releaseC();
  sessions.set("D", { id: "D", busy: false, lastIdle: 4 });
  releaseD();
  expect([...sessions.keys()]).toEqual(["C", "D"]);
  expect(() => capacity.reserve()).not.toThrow();
  expect(evicted).toEqual(["A", "B", "C"]);
});

test("a failed admission returns its reservation once", () => {
  const { evicted, capacity } = harness(1, [{ id: "A", busy: false, lastIdle: 1 }]);
  const release = capacity.reserve();
  release();
  release();
  expect(evicted).toEqual(["A"]);
  const again = capacity.reserve();
  expect(evicted).toEqual(["A"]);
  again();
});

test("claim capacity counts busy, initializing, and reserved sessions", () => {
  const { capacity } = harness(4, [
    { id: "A", busy: true, lastIdle: 1 },
    { id: "B", busy: false, initializing: true, lastIdle: 2 },
    { id: "C", busy: false, lastIdle: 3 },
  ]);
  expect(capacity.available()).toBe(2);
  const release = capacity.reserve();
  expect(capacity.available()).toBe(1);
  release();
  expect(capacity.available()).toBe(2);
});

test("maxActiveSessions caps concurrent active admissions and evicts oldest idle session at limit", () => {
  const { evicted, capacity } = harness(10, [
    { id: "A", busy: true, lastIdle: 1 },
    { id: "B", busy: false, initializing: true, lastIdle: 2 },
    { id: "C", busy: false, lastIdle: 3 },
    { id: "D", busy: false, lastIdle: 4 },
  ], 3);
  expect(capacity.available()).toBe(1);
  const release = capacity.reserve();
  expect(capacity.available()).toBe(0);
  expect(evicted).toEqual(["C", "D"]);
  expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
  release();
  expect(capacity.available()).toBe(1);
});

test("resident limit equals maxActiveSessions so idle hot sessions cannot exceed active cap", () => {
  const { evicted, capacity } = harness(100, [
    { id: "A", busy: false, lastIdle: 1 },
    { id: "B", busy: false, lastIdle: 2 },
  ], 2);
  const release = capacity.reserve();
  expect(evicted).toEqual(["A"]);
  release();
});

test("awaitingInboundUntil counts as occupied and is skipped by capacity eviction", () => {
  const future = Date.now() + 15_000;
  const { evicted, capacity } = harness(4, [
    { id: "A", busy: false, awaitingInboundUntil: future, lastIdle: 1 },
    { id: "B", busy: false, awaitingInboundUntil: future, lastIdle: 2 },
  ], 2);
  expect(capacity.available()).toBe(0);
  expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
  expect(evicted).toEqual([]);
});

test("inbound grace stays protected until its exact deadline then permits oldest idle eviction", () => {
  let now = 100_000;
  const clock = spyOn(Date, "now").mockImplementation(() => now);
  try {
    const { capacity, evicted } = harness(1000, [
      { id: "oldest", busy: false, lastIdle: 1, awaitingInboundUntil: now + 15_000 },
      { id: "newer", busy: false, lastIdle: 2, awaitingInboundUntil: now + 15_000 },
    ], 2);
    now += 14_999;
    expect(capacity.available()).toBe(0);
    expect(() => capacity.reserve()).toThrow(CapacityExhaustedError);
    expect(evicted).toEqual([]);
    now++;
    expect(capacity.available()).toBe(2);
    const release = capacity.reserve();
    expect(evicted).toEqual(["oldest"]);
    release();
  } finally {
    clock.mockRestore();
  }
});
