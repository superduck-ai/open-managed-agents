import { useQuery } from '@tanstack/react-query';
import { consoleApi } from '../../shared/api/client';
import { formatCurrencyCodeAmount } from '../../shared/lib/currency-code-amount';
import type { DailyCostRow, DailyCostSeries } from './DailyCostBarChart';

export type SandboxCostTotal = { currency: string; amount: string; provisional: boolean };
export type SandboxCostDay = SandboxCostTotal & { date: string };
export type SandboxCostReport = { configured: boolean; totals: SandboxCostTotal[]; daily: SandboxCostDay[] };

export function sandboxCostTotalLabel(totals: SandboxCostTotal[], locale: string) {
  return totals
    .map(({ amount, currency, provisional }) => {
      const label = formatCurrencyCodeAmount(Number(amount), currency, locale);
      return provisional ? `≈${label}` : label;
    })
    .join(' · ');
}

export function sandboxCostChart(
  days: SandboxCostDay[],
  startingOn: string,
  endingBefore: string,
): { rows: DailyCostRow[]; series: DailyCostSeries[] } {
  const currencies = [...new Set(days.map((day) => day.currency))];
  const amounts = new Map(days.map((day) => [`${day.date} ${day.currency}`, Number(day.amount)]));
  const rows: DailyCostRow[] = [];
  for (let time = Date.parse(startingOn); time < Date.parse(endingBefore); time += 86_400_000) {
    const date = new Date(time).toISOString().slice(0, 10);
    const costs = currencies.map((currency) => [currency, amounts.get(`${date} ${currency}`) ?? 0]);
    rows.push({ date: date.slice(5), ...Object.fromEntries(costs) });
  }
  return { rows, series: currencies.map((currency) => ({ key: currency, label: currency })) };
}

export function useSandboxCost(input: {
  orgUuid: string;
  workspaceId: string;
  startingOn: string;
  endingBefore: string;
}) {
  return useQuery({
    queryKey: ['console', 'sandbox-cost', input.orgUuid, input.workspaceId, input.startingOn, input.endingBefore],
    retry: false,
    queryFn: () => {
      const params = new URLSearchParams({ starting_on: input.startingOn, ending_before: input.endingBefore });
      if (input.workspaceId !== 'all-workspaces') {
        params.set('workspace_id', input.workspaceId);
      }
      return consoleApi<SandboxCostReport>(
        `/api/organizations/${encodeURIComponent(input.orgUuid)}/sandbox_cost?${params.toString()}`,
      );
    },
  });
}
