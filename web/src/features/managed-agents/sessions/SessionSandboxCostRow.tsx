import { useFormatters, useI18n } from '../../../shared/i18n';
import { Badge } from '../../../shared/ui/badge';
import { sessionSandboxCost } from './sessionSandboxCost';

export function SessionSandboxCostRow({ usage }: { usage: unknown }) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const cost = sessionSandboxCost(usage);
  if (!cost) {
    return null;
  }
  return (
    <section
      aria-label={msg('managedAgents.sessions.inspector.sandboxCost', 'Sandbox cost')}
      className="flex items-center justify-between gap-4 pt-4 font-medium"
    >
      <span>{msg('managedAgents.sessions.inspector.sandboxCost', 'Sandbox cost')}</span>
      <span className="flex items-center gap-2">
        {cost.provisional ? (
          <Badge variant="outline">{msg('managedAgents.sessions.inspector.sandboxCostEstimated', 'Estimated')}</Badge>
        ) : null}
        <span className="font-mono tabular-nums">{formatters.currency(cost.amount, cost.currency)}</span>
      </span>
    </section>
  );
}
