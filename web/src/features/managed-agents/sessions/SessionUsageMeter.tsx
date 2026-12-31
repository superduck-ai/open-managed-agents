import type { RefObject } from 'react';
import { useI18n } from '@/shared/i18n';
import { InputGroupButton } from '@/shared/ui/input-group';
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from '@/shared/ui/popover';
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
  const percent = Math.min(100, (context.used / context.capacity) * 100);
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
            ~{compactTokens(context.used)} / {compactTokens(context.capacity)}
          </span>
        </PopoverTitle>
        <ContextBreakdown context={context} percent={percent} />
      </PopoverContent>
    </Popover>
  );
}

function contextPercent(percent: number) {
  if (percent > 0 && percent < 1) return '<1%';
  if (percent > 99 && percent < 100) return '>99%';
  return `${Math.round(percent)}%`;
}

function ContextBreakdown({ context, percent }: { context: ContextReading; percent: number }) {
  const { msg } = useI18n();
  const parts = [
    {
      tokens: context.system_tokens,
      label: msg('managedAgents.sessions.usage.system', 'System prompt'),
      color: 'bg-muted-foreground',
    },
    {
      tokens: context.tools_tokens,
      label: msg('managedAgents.sessions.usage.tools', 'Tool definitions'),
      color: 'bg-chart-4',
    },
    {
      tokens: context.message_tokens,
      label: msg('managedAgents.sessions.usage.messages', 'Conversation'),
      color: 'bg-chart-1',
    },
  ];
  return (
    <>
      <div aria-hidden className="h-1.5 shrink-0 overflow-hidden rounded-full bg-muted">
        <div className="flex h-full bg-muted-foreground/10" style={{ width: `${percent}%` }}>
          {parts.map(({ label, color, tokens }) => (
            <div key={label} className={color} style={{ flex: tokens }} />
          ))}
        </div>
      </div>
      <dl className="grid gap-1.5 text-[13px] leading-5">
        {parts.map(({ label, color, tokens }) => (
          <div key={label} className="flex justify-between gap-2">
            <dt className="flex items-center gap-2 text-muted-foreground">
              <span aria-hidden className={`size-2 rounded-xs ${color}`} />
              {label}
            </dt>
            <dd>~{compactTokens(tokens)}</dd>
          </div>
        ))}
      </dl>
    </>
  );
}
