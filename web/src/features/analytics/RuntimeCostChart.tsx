import { DailyCostBarChart } from './DailyCostBarChart';
import type { RuntimeCostDay } from './runtimeCost';

export function RuntimeCostChart({ days, label }: { days: RuntimeCostDay[]; label: string }) {
  const rows = days.map((day) => ({ date: day.date.slice(5), cost: Number(day.amount) }));
  return <DailyCostBarChart rows={rows} series={[{ key: 'cost', label }]} />;
}
