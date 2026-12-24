import { expect, test } from 'bun:test';
import { sandboxCostChart, sandboxCostTotalLabel } from './sandboxCost';

test('totals keep currencies apart and mark estimates', () => {
  expect(sandboxCostTotalLabel([], 'en')).toBe('');
  expect(
    sandboxCostTotalLabel(
      [
        { currency: 'CNY', amount: '12.300000', provisional: true },
        { currency: 'USD', amount: '0.001200', provisional: false },
      ],
      'en',
    ),
  ).toBe('≈CNY 12.300000 · USD 0.001200');
});

test('chart covers every day with one series per currency', () => {
  expect(
    sandboxCostChart(
      [
        { date: '2026-12-08', currency: 'CNY', amount: '2.000000', provisional: false },
        { date: '2026-12-08', currency: 'USD', amount: '0.001200', provisional: true },
        { date: '2026-12-10', currency: 'CNY', amount: '10.300000', provisional: false },
      ],
      '2026-12-08',
      '2026-12-11',
    ),
  ).toEqual({
    rows: [
      { date: '12-08', CNY: 2, USD: 0.0012 },
      { date: '12-09', CNY: 0, USD: 0 },
      { date: '12-10', CNY: 10.3, USD: 0 },
    ],
    series: [
      { key: 'CNY', label: 'CNY' },
      { key: 'USD', label: 'USD' },
    ],
  });
});
