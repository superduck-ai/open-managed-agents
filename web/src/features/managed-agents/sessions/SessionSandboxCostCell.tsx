import { useFormatters, useI18n } from '../../../shared/i18n';
import { sessionSandboxCost } from './sessionSandboxCost';

export function SessionSandboxCostCell({ usage }: { usage: unknown }) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const cost = sessionSandboxCost(usage);
  if (!cost) {
    return '—';
  }
  const amount = formatters.currency(cost.amount, cost.currency, {
    minimumFractionDigits: 6,
    maximumFractionDigits: 6,
  });
  if (!cost.provisional) {
    return <span className="font-mono tabular-nums">{amount}</span>;
  }
  const estimated = msg('managedAgents.sessions.inspector.sandboxCostEstimated', 'Estimated');
  return (
    <span className="font-mono tabular-nums" title={estimated} aria-label={`${estimated} ${amount}`}>
      ≈{amount}
    </span>
  );
}
