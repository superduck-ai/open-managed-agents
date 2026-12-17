import { describe, expect, test } from 'bun:test';
import { optionalNumericValueFromKeys, sessionListCost, sessionModelUnpriced } from './utils';

describe('managed agent numeric fields', () => {
  test('skips blank strings before using a later numeric field', () => {
    expect(optionalNumericValueFromKeys({ primary: '  ', fallback: '42' }, ['primary', 'fallback'])).toBe(42);
  });

  test('parses structured and numeric session list costs', () => {
    expect(sessionListCost({ list_cost: { amount: '125', currency: 'EUR' } })).toEqual({
      amount: 1.25,
      currency: 'EUR',
    });
    expect(sessionListCost({ list_cost: { amount: '0.000397', currency: 'USD' } })).toEqual({
      amount: 0.000397,
      currency: 'USD',
    });
    expect(sessionListCost({ list_cost: 0.42 })).toEqual({ amount: 0.42, currency: 'USD' });
  });

  test('marks zero-cost sessions with unpriced model requests', () => {
    expect(sessionModelUnpriced(null)).toBe(false);
    expect(sessionModelUnpriced({ list_cost: { amount: '0.000000', currency: 'USD' } })).toBe(false);
    expect(
      sessionModelUnpriced({ list_cost: { amount: '0.250000', currency: 'USD' }, unpriced_model_requests: 2 }),
    ).toBe(false);
    expect(
      sessionModelUnpriced({ list_cost: { amount: '0.000000', currency: 'USD' }, unpriced_model_requests: 2 }),
    ).toBe(true);
    expect(sessionModelUnpriced({ unpriced_model_requests: 1 })).toBe(true);
  });
});
