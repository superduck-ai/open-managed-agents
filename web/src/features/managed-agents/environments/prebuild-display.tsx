import { useEffect, useState } from 'react';
import { Check, Circle, CircleHelp, CircleMinus, LoaderCircle, TriangleAlert } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { Badge } from '../../../shared/ui/badge';
import {
  prebuildIsActive,
  type EnvironmentPrebuild,
  type PrebuildAction,
  type PrebuildStage,
  type PrebuildState,
} from './prebuild';

const stateMessages = {
  idle: ['environmentPrebuild.idle', 'Not built'],
  queued: ['environmentPrebuild.queued', 'Queued'],
  submitting: ['environmentPrebuild.preparing', 'Building'],
  running: ['environmentPrebuild.preparing', 'Building'],
  canceling: ['environmentPrebuild.canceling', 'Canceling'],
  cancelled: ['environmentPrebuild.cancelled', 'Canceled'],
  failed: ['environmentPrebuild.failed', 'Build failed'],
  unknown: ['environmentPrebuild.unknown', 'Status unconfirmed'],
  ready: ['environmentPrebuild.ready', 'Ready'],
  skipped: ['environmentPrebuild.skipped', 'Skipped'],
} as const;

const stateIcons: Partial<Record<PrebuildState, typeof Check>> = {
  ready: Check,
  failed: TriangleAlert,
  unknown: CircleHelp,
  skipped: CircleMinus,
};

const stateToneClasses: Partial<Record<PrebuildState, string>> = {
  ready: 'text-success',
  failed: 'text-destructive',
  unknown: 'text-[var(--warning)]',
  idle: 'text-muted-foreground',
  cancelled: 'text-muted-foreground',
  skipped: 'text-muted-foreground',
};

const actionLabels: Record<PrebuildAction, [string, string]> = {
  cancel: ['common.cancel', 'Cancel'],
  rebuild: ['environmentPrebuild.rebuild', 'Rebuild'],
  start: ['common.retry', 'Retry'],
};

export function prebuildActionLabel(
  prebuild: Pick<EnvironmentPrebuild, 'state'>,
  action: PrebuildAction,
  msg: ReturnType<typeof useI18n>['msg'],
) {
  const [id, fallback] =
    action === 'start' && prebuild.state === 'idle'
      ? (['environmentPrebuild.start', 'Build now'] as const)
      : actionLabels[action];
  return msg(id, fallback);
}

export function prebuildStageLabel(stage: PrebuildStage, msg: ReturnType<typeof useI18n>['msg']) {
  return stage === 'image'
    ? msg('environmentPrebuild.image', 'Build image')
    : msg('environmentPrebuild.template', 'Build template');
}

export function PrebuildIcon({ state }: { state: PrebuildState }) {
  const active = prebuildIsActive(state);
  const Icon = active ? LoaderCircle : stateIcons[state] || Circle;
  const tone = active ? 'text-[var(--blue-11)]' : (stateToneClasses[state] ?? '');
  return (
    <Icon
      aria-hidden
      className={`size-3.5 shrink-0 ${tone} ${active ? 'animate-spin motion-reduce:animate-none' : ''}`}
      strokeWidth={1.5}
    />
  );
}

export function PrebuildStateText({ state }: { state: PrebuildState }) {
  const { msg } = useI18n();
  const [id, fallback] = stateMessages[state] || stateMessages.unknown;
  return <>{msg(id, fallback)}</>;
}

export function PrebuildLabel({ state, outdated, live }: { state: PrebuildState; outdated?: boolean; live?: boolean }) {
  const { msg } = useI18n();
  const textTone =
    state === 'failed'
      ? 'text-destructive'
      : state === 'unknown' || outdated
        ? 'text-[var(--warning)]'
        : state === 'idle' || state === 'cancelled' || state === 'skipped'
          ? 'text-muted-foreground'
          : 'text-foreground';
  return (
    <span
      aria-live={live ? 'polite' : undefined}
      className={`inline-flex items-center gap-1.5 font-medium leading-4 ${textTone}`}
    >
      <PrebuildIcon state={state} />
      <span>{outdated ? msg('environmentPrebuild.outdated', 'Needs build') : <PrebuildStateText state={state} />}</span>
    </span>
  );
}

export function PrebuildTemplateNotice({ prebuild }: { prebuild: EnvironmentPrebuild }) {
  const { msg } = useI18n();
  if (prebuild.state === 'ready' || prebuild.activeTemplateSource !== 'previous') return null;
  return (
    <Badge variant="secondary" className="rounded-md font-normal text-muted-foreground">
      {msg('environmentPrebuild.usingPrevious', 'Using previous build')}
    </Badge>
  );
}

export function PrebuildTime({ prebuild }: { prebuild: EnvironmentPrebuild }) {
  const { locale } = useI18n();
  if (!prebuild.createdAt) return null;
  return (
    <time dateTime={prebuild.createdAt} title={new Date(prebuild.createdAt).toLocaleString(locale)}>
      {new Intl.DateTimeFormat(locale, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }).format(
        new Date(prebuild.createdAt),
      )}
    </time>
  );
}

export function PrebuildDuration({ prebuild }: { prebuild: EnvironmentPrebuild }) {
  const { locale } = useI18n();
  const running = Boolean(prebuild.createdAt && !prebuild.finishedAt && prebuildIsActive(prebuild.state));
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!running) return;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [running, prebuild.createdAt]);
  if (!prebuild.createdAt || (!prebuild.finishedAt && !prebuildIsActive(prebuild.state))) return <>—</>;
  const seconds = Math.max(
    0,
    Math.floor(((prebuild.finishedAt ? Date.parse(prebuild.finishedAt) : now) - Date.parse(prebuild.createdAt)) / 1000),
  );
  const format = (value: number, unit: string) =>
    new Intl.NumberFormat(locale, { style: 'unit', unit, unitDisplay: 'narrow' }).format(value);
  return (
    <span className="tabular-nums">
      {seconds < 60
        ? format(seconds, 'second')
        : `${format(Math.floor(seconds / 60), 'minute')} ${format(seconds % 60, 'second')}`}
    </span>
  );
}
