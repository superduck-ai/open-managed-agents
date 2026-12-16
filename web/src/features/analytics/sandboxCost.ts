import { useQuery } from '@tanstack/react-query';
import { consoleApi } from '../../shared/api/client';
import type { DailyCostRow, DailyCostSeries } from './DailyCostBarChart';

export type SandboxCostAmount = { currency: string; amount: string };
export type SandboxCostGroup = SandboxCostAmount & { id: string; label: string };
export type SandboxCostDay = SandboxCostAmount & { date: string; provisional: boolean; groups: SandboxCostGroup[] };
export type SandboxCostReport = {
  configured: boolean;
  synced_at: string | null;
  totals: SandboxCostAmount[];
  daily: SandboxCostDay[];
  groups: SandboxCostGroup[];
};

export function isSandboxCostReport(value: unknown): value is SandboxCostReport {
  if (!value || typeof value !== 'object') {
    return false;
  }
  const report = value as SandboxCostReport;
  return typeof report.configured === 'boolean' && Array.isArray(report.totals) && Array.isArray(report.daily);
}

export function formatSandboxAmount(amount: string, currency: string, locale: string) {
  return new Intl.NumberFormat(locale, {
    style: 'currency',
    currency,
    currencyDisplay: 'narrowSymbol',
    minimumFractionDigits: 2,
    maximumFractionDigits: 4,
  }).format(Number(amount));
}

export function sandboxCostTotalLabel(
  report: SandboxCostReport | undefined,
  locale: string,
  labels: { loading: string; unconfigured: string; empty: string },
) {
  if (!report) {
    return labels.loading;
  }
  if (!report.configured) {
    return labels.unconfigured;
  }
  if (report.totals.length === 0) {
    return labels.empty;
  }
  return report.totals.map((total) => formatSandboxAmount(total.amount, total.currency, locale)).join(' · ');
}

export function sandboxCostProvisional(report: SandboxCostReport | undefined) {
  return Boolean(report?.daily.some((day) => day.provisional));
}

export function sandboxCostChart(days: SandboxCostDay[]): { rows: DailyCostRow[]; series: DailyCostSeries[] } {
  const currencies = [...new Set(days.map((day) => day.currency))];
  const byDate = new Map<string, DailyCostRow>();
  for (const day of days) {
    const date = day.date.slice(5);
    const row = byDate.get(date) ?? { date };
    row[day.currency] = Number(day.amount);
    byDate.set(date, row);
  }
  return { rows: [...byDate.values()], series: currencies.map((currency) => ({ key: currency, label: currency })) };
}

export function useSandboxCost(input: {
  orgUuid: string;
  workspaceId: string;
  startingOn: string;
  endingBefore: string;
  enabled: boolean;
}) {
  return useQuery({
    queryKey: ['console', 'sandbox-cost', input.orgUuid, input.workspaceId, input.startingOn, input.endingBefore],
    enabled: input.enabled && Boolean(input.orgUuid),
    retry: false,
    queryFn: () => {
      const params = new URLSearchParams({
        starting_on: input.startingOn,
        ending_before: input.endingBefore,
        group_by: 'workspace',
      });
      if (input.workspaceId && input.workspaceId !== 'all-workspaces') {
        params.set('workspace_id', input.workspaceId);
      }
      return consoleApi<SandboxCostReport>(
        `/api/organizations/${encodeURIComponent(input.orgUuid)}/sandbox_cost?${params.toString()}`,
      );
    },
  });
}
