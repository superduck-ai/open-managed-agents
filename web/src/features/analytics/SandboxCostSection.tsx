import { useI18n } from '@/shared/i18n';
import { Card, CardContent, CardHeader, CardTitle } from '@/shared/ui/card';
import { MetricPanel } from './analytics-chrome';
import { DailyCostBarChart } from './DailyCostBarChart';
import {
  isSandboxCostReport,
  sandboxCostChart,
  sandboxCostProvisional,
  sandboxCostTotalLabel,
  useSandboxCost,
  type SandboxCostReport,
} from './sandboxCost';

export function SandboxCostSection({
  orgUuid,
  workspaceId,
  startingOn,
  endingBefore,
}: {
  orgUuid: string;
  workspaceId: string;
  startingOn: string;
  endingBefore: string;
}) {
  const { msg, locale } = useI18n();
  const query = useSandboxCost({ orgUuid, workspaceId, startingOn, endingBefore, enabled: true });
  if (query.isError) {
    return null;
  }
  const report = isSandboxCostReport(query.data) ? query.data : undefined;
  const value = sandboxCostTotalLabel(report, locale, {
    loading: msg('common.loading', 'Loading...'),
    unconfigured: msg('analytics.cost.notConfigured', 'Not configured'),
    empty: '—',
  });
  return (
    <>
      <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
        <MetricPanel
          title={msg('analytics.cost.sandboxCost', 'Sandbox cost')}
          value={value}
          detail={sandboxCostProvisional(report) ? msg('analytics.cost.sandboxCostEstimated', 'Estimated') : undefined}
        />
      </div>
      <SandboxCostChartCard report={report} />
    </>
  );
}

function SandboxCostChartCard({ report }: { report: SandboxCostReport | undefined }) {
  const { msg } = useI18n();
  if (!report?.configured || report.daily.length === 0) {
    return null;
  }
  const chart = sandboxCostChart(report.daily);
  return (
    <Card>
      <CardHeader>
        <CardTitle>{msg('analytics.cost.dailySandboxCost', 'Daily sandbox cost')}</CardTitle>
      </CardHeader>
      <CardContent>
        <DailyCostBarChart rows={chart.rows} series={chart.series} />
      </CardContent>
    </Card>
  );
}
