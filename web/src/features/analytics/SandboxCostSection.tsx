import { useI18n } from '@/shared/i18n';
import { Card, CardContent, CardHeader, CardTitle } from '@/shared/ui/card';
import { MetricPanel } from './analytics-chrome';
import { DailyCostBarChart } from './DailyCostBarChart';
import { sandboxCostChart, sandboxCostTotalLabel, useSandboxCost } from './sandboxCost';

export function SandboxCostSection(props: {
  orgUuid: string;
  workspaceId: string;
  startingOn: string;
  endingBefore: string;
}) {
  const { msg, locale } = useI18n();
  const { data: report } = useSandboxCost(props);
  if (!report?.configured) {
    return null;
  }
  return (
    <>
      <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
        <MetricPanel
          title={msg('analytics.cost.sandboxCost', 'Sandbox cost')}
          value={sandboxCostTotalLabel(report.totals, locale) || '—'}
        />
      </div>
      {report.daily.length > 0 ? (
        <Card>
          <CardHeader>
            <CardTitle>{msg('analytics.cost.dailySandboxCost', 'Daily sandbox cost')}</CardTitle>
          </CardHeader>
          <CardContent>
            <DailyCostBarChart {...sandboxCostChart(report.daily, props.startingOn, props.endingBefore)} />
          </CardContent>
        </Card>
      ) : null}
    </>
  );
}
