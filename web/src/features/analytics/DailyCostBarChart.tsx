import { Bar, BarChart, CartesianGrid, XAxis, YAxis } from 'recharts';
import { ChartContainer, ChartTooltip, ChartTooltipContent, type ChartConfig } from '../../shared/ui/chart';

export type DailyCostSeries = { key: string; label: string };
export type DailyCostRow = { date: string } & Record<string, number | string>;

export function DailyCostBarChart({ rows, series }: { rows: DailyCostRow[]; series: DailyCostSeries[] }) {
  const config: ChartConfig = Object.fromEntries(
    series.map((item, index) => [item.key, { label: item.label, color: `var(--chart-${(index % 5) + 1})` }]),
  );
  return (
    <ChartContainer config={config} className="h-[360px] w-full px-2 py-4">
      <BarChart data={rows}>
        <CartesianGrid vertical={false} />
        <XAxis dataKey="date" tickLine={false} axisLine={false} />
        <YAxis tickLine={false} axisLine={false} width={56} />
        <ChartTooltip content={<ChartTooltipContent />} />
        {series.map((item) => (
          <Bar key={item.key} dataKey={item.key} fill={`var(--color-${item.key})`} radius={3} />
        ))}
      </BarChart>
    </ChartContainer>
  );
}
