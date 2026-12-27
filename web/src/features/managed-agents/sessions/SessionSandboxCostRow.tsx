import { useI18n } from '../../../shared/i18n';
import { formatCurrencyCodeAmount } from '../../../shared/lib/currency-code-amount';
import type { SessionSandboxCost } from './sessionSandboxCost';

export function SessionSandboxCostRow({ cost }: { cost: SessionSandboxCost | null }) {
  const { msg, locale } = useI18n();
  if (!cost) {
    return null;
  }
  const amount = formatCurrencyCodeAmount(cost.amount, cost.currency, locale);
  const estimated = cost.provisional
    ? msg('managedAgents.sessions.inspector.sandboxCostEstimated', 'Estimated')
    : undefined;
  return (
    <div className="flex items-center justify-between gap-4 pt-4 font-medium">
      <span>{msg('managedAgents.sessions.inspector.sandboxCost', 'Sandbox cost')}</span>
      <span className="font-mono tabular-nums" title={estimated}>
        {estimated ? `≈${amount}` : amount}
      </span>
    </div>
  );
}
