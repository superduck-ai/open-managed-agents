import { describe, expect, test } from 'bun:test';
import { resolveRunningToolElapsedMs, RUNNING_TOOL_ELAPSED_THRESHOLD_MS } from './useRunningToolElapsedMs';

describe('useRunningToolElapsedMs', () => {
  test('returns undefined when inactive or missing start time', () => {
    expect(RUNNING_TOOL_ELAPSED_THRESHOLD_MS).toBe(3000);
    expect(resolveRunningToolElapsedMs(1000, false, 10000)).toBeUndefined();
    expect(resolveRunningToolElapsedMs(undefined, true, 10000)).toBeUndefined();
    expect(resolveRunningToolElapsedMs(Number.NaN, true, 10000)).toBeUndefined();
  });

  test('suppresses elapsed time below 3s threshold and reports it once reached', () => {
    expect(resolveRunningToolElapsedMs(1000, true, 3999)).toBeUndefined();
    expect(resolveRunningToolElapsedMs(1000, true, 4000)).toBe(3000);
    expect(resolveRunningToolElapsedMs(1000, true, 6200)).toBe(5200);
  });
});
