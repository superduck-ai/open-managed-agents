import { useI18n } from '../../../shared/i18n';
import { Badge } from '../../../shared/ui/badge';
import { type AgentApiResponse } from '../types';
import { agentModelName } from './model';
import { agentModelEffort, modelEffortLabel } from './model-effort';
import { objectRecord } from '../utils';

export function AgentModelSummary({ model }: { model: AgentApiResponse['model'] }) {
  const { msg } = useI18n();
  const effort = agentModelEffort(model);
  const fast = objectRecord(model).speed === 'fast';
  return (
    <div className="flex flex-wrap items-center gap-2 font-sans text-sm leading-6 text-foreground">
      <span className="min-w-0">{agentModelName(model) || '-'}</span>
      {fast ? (
        <Badge
          variant="secondary"
          className="h-auto rounded-md px-2 py-0.5 text-xs font-semibold text-secondary-foreground"
        >
          Fast
        </Badge>
      ) : null}
      {effort ? (
        <Badge variant="secondary" className="h-auto rounded-md px-2 py-0.5 text-xs font-semibold">
          {msg('managedAgents.agents.modelEffort.current', 'Thinking effort: {level}', {
            level: modelEffortLabel(msg, effort),
          })}
        </Badge>
      ) : null}
    </div>
  );
}
