import { Area, AreaChart, CartesianGrid, XAxis, YAxis } from 'recharts';
import { ChartContainer, ChartTooltip, ChartTooltipContent } from '@/shared/ui/chart';

export function OverviewSessionChart({
  data,
  label,
  ariaLabel,
}: {
  data: Array<{ date: string; sessions: number }>;
  label: string;
  ariaLabel: string;
}) {
  return (
    <ChartContainer
      config={{ sessions: { label, color: 'var(--chart-1)' } }}
      className="mt-6 h-52 w-full aspect-auto"
      aria-label={ariaLabel}
    >
      <AreaChart data={data} accessibilityLayer margin={{ left: -15, right: 8, top: 8, bottom: 0 }}>
        <CartesianGrid vertical={false} stroke="var(--border)" />
        <XAxis dataKey="date" tickLine={false} axisLine={false} minTickGap={36} tickMargin={10} />
        <YAxis tickLine={false} axisLine={false} allowDecimals={false} tickMargin={10} />
        <ChartTooltip content={<ChartTooltipContent />} />
        <Area
          type="monotone"
          dataKey="sessions"
          stroke="var(--chart-1)"
          strokeWidth={1.5}
          fill="var(--violet-a3)"
          isAnimationActive={false}
        />
      </AreaChart>
    </ChartContainer>
  );
}
