import { describe, expect, test } from 'bun:test';
import { isSandboxCostReport, sandboxCostChart, sandboxCostProvisional, sandboxCostTotalLabel } from './sandboxCost';

const labels = { loading: 'Loading', unconfigured: 'Not configured', empty: '—' };

describe('sandbox cost', () => {
  test('rejects payloads that are not sandbox cost reports', () => {
    expect(isSandboxCostReport(undefined)).toBe(false);
    expect(isSandboxCostReport({ total: '1', daily: [] })).toBe(false);
  });

  test('labels loading, unconfigured and empty reports', () => {
    expect(sandboxCostTotalLabel(undefined, 'en', labels)).toBe('Loading');
    const empty = { configured: true, synced_at: null, totals: [], daily: [], groups: [] };
    expect(sandboxCostTotalLabel({ ...empty, configured: false }, 'en', labels)).toBe('Not configured');
    expect(sandboxCostTotalLabel(empty, 'en', labels)).toBe('—');
    expect(sandboxCostProvisional(empty)).toBe(false);
  });

  test('formats each currency separately and charts one series per currency', () => {
    const report = {
      configured: true,
      synced_at: null,
      totals: [
        { currency: 'CNY', amount: '12.300000' },
        { currency: 'USD', amount: '0.001200' },
      ],
      daily: [
        { date: '2026-12-08', currency: 'CNY', amount: '2.000000', provisional: false, groups: [] },
        { date: '2026-12-08', currency: 'USD', amount: '0.001200', provisional: true, groups: [] },
        { date: '2026-12-09', currency: 'CNY', amount: '10.300000', provisional: false, groups: [] },
      ],
      groups: [],
    };
    expect(isSandboxCostReport(report)).toBe(true);
    expect(sandboxCostTotalLabel(report, 'en', labels)).toBe('¥12.30 · $0.0012');
    expect(sandboxCostProvisional(report)).toBe(true);
    expect(sandboxCostChart(report.daily)).toEqual({
      rows: [
        { date: '12-08', CNY: 2, USD: 0.0012 },
        { date: '12-09', CNY: 10.3 },
      ],
      series: [
        { key: 'CNY', label: 'CNY' },
        { key: 'USD', label: 'USD' },
      ],
    });
  });
});
