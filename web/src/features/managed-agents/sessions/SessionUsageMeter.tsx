import { useMemo, type RefObject } from 'react';
import { useI18n } from '@/shared/i18n';
import { InputGroupButton } from '@/shared/ui/input-group';
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from '@/shared/ui/popover';
import { estimateContextParts, type ContextPartKind } from './sessionContextBreakdown';
import { compactTokens, type ContextReading } from './sessionUsage';

export function SessionModelLabel({ model }: { model: string }) {
  const { msg } = useI18n();
  if (!model) return null;
  return (
    <div className="mt-1.5 truncate px-4 text-center text-xs leading-5 text-muted-foreground" title={model}>
      <span className="sr-only">{msg('managedAgents.sessions.trace.model', 'Model')} </span>
      {model}
    </div>
  );
}

export function SessionUsageMeter({
  anchor,
  context,
}: {
  anchor?: RefObject<HTMLDivElement | null>;
  context: ContextReading | null;
}) {
  const { msg } = useI18n();
  if (!context) return null;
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
        <PopoverTitle className="flex flex-wrap items-baseline justify-between gap-1 text-sm font-medium">
          <span>{label}</span>
          <span>
            {compactTokens(context.used)} / {compactTokens(context.capacity)}
          </span>
        </PopoverTitle>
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
  const { events, end, agent, used, percent } = context;
  const parts = useMemo(() => estimateContextParts(events, end, agent, used), [events, end, agent, used]);
  const labels: Record<ContextPartKind, { label: string; color: string }> = {
    system: { label: msg('managedAgents.sessions.usage.system', 'System prompt'), color: 'bg-muted-foreground' },
    tools: { label: msg('managedAgents.sessions.usage.tools', 'Tool definitions'), color: 'bg-chart-4' },
    messages: { label: msg('managedAgents.sessions.usage.messages', 'Conversation'), color: 'bg-chart-1' },
    documents: { label: msg('managedAgents.sessions.usage.documents', 'Text documents'), color: 'bg-chart-5' },
    calls: { label: msg('managedAgents.sessions.usage.calls', 'Tool calls'), color: 'bg-chart-3' },
    results: { label: msg('managedAgents.sessions.usage.results', 'Tool results'), color: 'bg-chart-2' },
    mcp: { label: msg('managedAgents.sessions.usage.mcp', 'MCP results'), color: 'bg-chart-2/60' },
    threads: { label: msg('managedAgents.sessions.usage.threads', 'Subagent replies'), color: 'bg-chart-4/60' },
    unknown: { label: msg('managedAgents.sessions.usage.unknown', 'Unattributed'), color: 'bg-muted-foreground/45' },
  };
  return (
    <>
      <div aria-hidden className="h-1.5 shrink-0 overflow-hidden rounded-full bg-muted">
        <div className="flex h-full bg-muted-foreground/10" style={{ width: `${percent}%` }}>
          {parts.length ? (
            parts.map(({ kind, tokens }) => <div key={kind} className={labels[kind].color} style={{ flex: tokens }} />)
          ) : (
            <div className="w-full bg-muted-foreground" />
          )}
        </div>
      </div>
      {parts.length > 0 && (
        <dl className="grid gap-1.5 text-[13px] leading-5">
          {parts.map(({ kind, tokens }) => (
            <div key={kind} className="flex justify-between gap-2">
              <dt className="flex items-center gap-2 text-muted-foreground">
                <span aria-hidden className={`size-2 rounded-xs ${labels[kind].color}`} />
                {labels[kind].label}
              </dt>
              <dd>~{compactTokens(tokens)}</dd>
            </div>
          ))}
        </dl>
      )}
      <p className="text-xs text-muted-foreground">
        {parts.length
          ? msg('managedAgents.sessions.usage.estimate', 'Last request · Estimates use visible content')
          : msg('managedAgents.sessions.usage.unavailable', 'No breakdown available for the last request')}
      </p>
    </>
  );
}
