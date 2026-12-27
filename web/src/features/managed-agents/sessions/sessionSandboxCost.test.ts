import { describe, expect, test } from 'bun:test';
import { sessionSandboxCost } from './sessionSandboxCost';

describe('session sandbox cost', () => {
  test('ignores missing or malformed values', () => {
    expect(sessionSandboxCost(undefined)).toBeNull();
    expect(sessionSandboxCost({ list_cost: { amount: '1', currency: 'USD' } })).toBeNull();
    expect(sessionSandboxCost({ sandbox_cost: { amount: 'x', currency: 'CNY' } })).toBeNull();
    expect(sessionSandboxCost({ sandbox_cost: { amount: '1.000000', currency: 'yuan' } })).toBeNull();
  });

  test('reads the amount in the returned currency', () => {
    expect(
      sessionSandboxCost({
        sandbox_cost: { amount: '1.250000', currency: 'CNY', provisional: true, as_of: '2026-12-09T08:00:00Z' },
      }),
    ).toEqual({ amount: 1.25, currency: 'CNY', provisional: true });
  });
});
