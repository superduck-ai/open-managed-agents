import { useI18n } from '../../../shared/i18n';
import { Tooltip, TooltipContent, TooltipTrigger } from '../../../shared/ui/tooltip';

export function UnpricedCost() {
  const { msg } = useI18n();
  const label = msg('managedAgents.sessions.unpricedModel', 'Model has no list price');
  return (
    <Tooltip>
      <TooltipTrigger render={<span aria-label={label} className="cursor-help" tabIndex={0} />}>—</TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  );
}
