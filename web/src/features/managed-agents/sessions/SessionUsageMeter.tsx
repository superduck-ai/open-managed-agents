import type { RefObject } from 'react';
import { useI18n } from '@/shared/i18n';
import { InputGroupButton } from '@/shared/ui/input-group';
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from '@/shared/ui/popover';
import { compactTokens, type ContextReading } from './sessionUsage';

export function SessionModelLabel({ mainLane, model }: { mainLane: boolean; model: string }) {
  const { msg } = useI18n();
  if (!mainLane || !model) return null;
  return (
    <div className="mt-1.5 truncate px-4 text-center text-xs leading-5 text-muted-foreground" title={model}>
      <span className="sr-only">{msg('managedAgents.sessions.trace.model', 'Model')} </span>
      {model}
    </div>
  );
}

export function SessionUsageMeter({
  anchor,
  mainLane,
  context,
}: {
  anchor?: RefObject<HTMLDivElement | null>;
  mainLane: boolean;
  context: ContextReading | null;
}) {
  const { msg } = useI18n();
  if (!mainLane || !context) return null;
  const { percent } = context;
  const reading = contextPercent(percent);
  const label = msg('managedAgents.sessions.usage.context', 'Context used {percent}', { percent: reading });
  return (
    <Popover>
      <PopoverTrigger
        openOnHover
        delay={350}
        aria-label={label}
        render={
          <InputGroupButton
            type="button"
            variant="ghost"
            size="icon-sm"
            className="size-7 rounded-full text-muted-foreground hover:bg-session-hover hover:text-foreground focus-visible:ring-[0.5px] focus-visible:ring-foreground"
          />
        }
      >
        <svg aria-hidden viewBox="0 0 20 20" className="size-[18px] -rotate-90 fill-none stroke-[2.5]">
          <circle cx="10" cy="10" r="8" className="stroke-muted-foreground/35" />
          {percent > 0 && (
            <circle
              cx="10"
              cy="10"
              r="8"
              className="stroke-current"
              pathLength="100"
              strokeDasharray={`${percent} 100`}
            />
          )}
        </svg>
      </PopoverTrigger>
      <PopoverContent
        anchor={anchor}
        aria-label={label}
        side="top"
        align="end"
        sideOffset={8}
        className="w-72 max-w-[calc(100vw-1.5rem)] gap-2.5 p-3.5 text-xs tabular-nums"
      >
        <PopoverTitle className="text-xs text-muted-foreground">
          {msg('managedAgents.sessions.usage.lastPrompt', 'Context window · Last request')}
        </PopoverTitle>
        <div className="flex flex-wrap items-baseline justify-between gap-1">
          <span className="font-medium">
            {msg('managedAgents.sessions.usage.used', '{percent} used', { percent: reading })}
          </span>
          <span className="text-muted-foreground">
            {compactTokens(context.used)} / {compactTokens(context.capacity)} tokens
          </span>
        </div>
        <ContextBreakdown context={context} />
      </PopoverContent>
    </Popover>
  );
}

function contextPercent(percent: number) {
  if (percent > 0 && percent < 1) return '<1%';
  if (percent > 99 && percent < 100) return '>99%';
  return `${Math.round(percent)}%`;
}

function ContextBreakdown({ context }: { context: ContextReading }) {
  const { msg } = useI18n();
  const { cacheRead, otherInput, percent, free } = context;
  const parts = cacheRead
    ? [
        {
          label: msg('managedAgents.sessions.trace.cacheRead', 'Cache read'),
          value: cacheRead,
          color: 'bg-foreground/70',
        },
        {
          label: msg('managedAgents.sessions.usage.otherInput', 'Other input'),
          value: otherInput,
          color: 'bg-foreground/40',
        },
      ]
    : [
        {
          label: msg('managedAgents.observability.inputTokens', 'Input tokens'),
          value: otherInput,
          color: 'bg-foreground/70',
        },
      ];
  const rows = [
    ...parts,
    { label: msg('managedAgents.sessions.usage.free', 'Free'), value: free, color: 'border border-muted-foreground' },
  ];
  return (
    <>
      <div aria-hidden className="h-1.5 overflow-hidden rounded-full bg-muted">
        <div className="flex h-full" style={{ width: `${percent}%` }}>
          {parts.map((part) => (
            <div key={part.label} className={part.color} style={{ flex: part.value }} />
          ))}
        </div>
      </div>
      <dl className="grid gap-1.5">
        {rows.map((row) => (
          <div key={row.label} className="flex justify-between gap-2">
            <dt className="flex items-center gap-2">
              <span aria-hidden className={`size-2 rounded-full ${row.color}`} />
              {row.label}
            </dt>
            <dd>{compactTokens(row.value)}</dd>
          </div>
        ))}
      </dl>
    </>
  );
}
