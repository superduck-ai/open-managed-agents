import { useState } from 'react';
import { useMutation } from '@tanstack/react-query';
import { LoaderCircle, ScrollText } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { Button } from '../../../shared/ui/button';
import { Dialog } from '../../../shared/ui/dialog';
import type { EnvironmentApiResponse, EnvironmentEditValues } from '../types';
import { environmentEditValues } from '../resources/model';
import {
  buildSpecKey,
  isGenericPrebuildFailure,
  prebuildAction,
  prebuildFailure,
  prebuildIsActive,
  useEnvironmentPrebuild,
  type EnvironmentPrebuild,
  type PrebuildAction,
} from './prebuild';
import {
  PrebuildDuration,
  PrebuildLabel,
  PrebuildTemplateNotice,
  PrebuildTime,
  prebuildActionLabel,
  prebuildStageLabel,
} from './prebuild-display';
import { EnvironmentPrebuildDialog } from './prebuild-dialog';

export function EnvironmentPrebuildStatus({
  entity,
  workspaceId,
  values,
  readOnly,
}: {
  entity?: EnvironmentApiResponse;
  workspaceId: string;
  values: EnvironmentEditValues;
  readOnly?: boolean;
}) {
  const { msg } = useI18n();
  const savedSpecKey = buildSpecKey(entity && environmentEditValues(entity));
  const draftSpecKey = buildSpecKey(values);
  const query = useEnvironmentPrebuild(workspaceId, entity?.id, savedSpecKey);
  const [open, setOpen] = useState(false);
  const prebuild = query.data;
  const changed = draftSpecKey !== savedSpecKey;
  const mutation = useMutation({
    mutationFn: (action: PrebuildAction) => {
      if (action === 'cancel')
        return anthropicBetaApi.environments.prebuild.cancel(entity!.id, workspaceId, { job_id: prebuild!.jobId });
      return action === 'rebuild'
        ? anthropicBetaApi.environments.prebuild.rebuild(entity!.id, workspaceId)
        : anthropicBetaApi.environments.prebuild.start(entity!.id, workspaceId);
    },
    onSettled: async () => {
      await query.refetch();
    },
  });
  if (!draftSpecKey && !savedSpecKey) return null;
  if (changed || !entity) {
    return (
      <div className="mt-4 flex max-w-3xl flex-wrap items-center justify-between gap-2 rounded-lg border-[0.5px] border-border bg-muted/40 px-3 py-2 text-xs">
        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
          <span className="font-medium text-foreground">{msg('environmentPrebuild.title', 'Environment build')}</span>
          <span className="text-muted-foreground">{msg('environmentPrebuild.unsaved', 'Unsaved')}</span>
        </div>
        <span className="text-muted-foreground">
          {msg('environmentPrebuild.unsavedHint', 'Try live, save only, or save and build')}
        </span>
      </div>
    );
  }
  if (query.isPending) {
    return (
      <div
        role="status"
        className="mt-4 flex max-w-3xl items-center gap-2 rounded-lg border-[0.5px] border-border bg-muted/30 px-3 py-2 text-xs text-muted-foreground"
      >
        <LoaderCircle aria-hidden className="size-3.5 animate-spin motion-reduce:animate-none" strokeWidth={1.5} />
        <span>{msg('common.loading', 'Loading...')}</span>
      </div>
    );
  }
  if (query.isError) {
    return (
      <div className="mt-4 flex max-w-3xl items-center justify-between gap-2 rounded-lg border-[0.5px] border-border bg-muted/30 px-3 py-2 text-xs text-muted-foreground">
        <span>{msg('environmentPrebuild.title', 'Environment build')}</span>
        <Button type="button" variant="ghost" size="xs" onClick={() => void query.refetch()}>
          {msg('environmentPrebuild.statusUnavailable', 'Retry status')}
        </Button>
      </div>
    );
  }
  if (!prebuild || (prebuild.state === 'idle' && !prebuild.canStart)) return null;
  const openDialog = () => {
    setOpen(true);
    void query.refetch();
    if (!mutation.isPending) mutation.reset();
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) void query.refetch();
        if (!mutation.isPending) mutation.reset();
      }}
    >
      <PrebuildStatusBar
        prebuild={prebuild}
        readOnly={readOnly}
        busy={mutation.isPending}
        error={mutation.isError && !open}
        onOpen={openDialog}
        onAction={(action) => mutation.mutate(action)}
      />
      {open ? (
        <EnvironmentPrebuildDialog
          environmentId={entity.id}
          workspaceId={workspaceId}
          prebuild={prebuild}
          readOnly={readOnly}
          busy={mutation.isPending}
          error={mutation.isError}
          onAction={(action) => mutation.mutate(action)}
        />
      ) : null}
    </Dialog>
  );
}

function prebuildSurfaceClass(state: EnvironmentPrebuild['state'], outdated: boolean) {
  if (prebuildIsActive(state)) return 'border-[var(--blue-a6)] bg-[var(--blue-a2)]';
  if (state === 'failed') return 'border-[var(--red-a6)] bg-[var(--red-a2)]';
  if (state === 'unknown' || outdated) return 'border-[var(--amber-a6)] bg-[var(--amber-a2)]';
  return 'border-border bg-card';
}

function prebuildButtonStyles(
  action: PrebuildAction | null,
  state: EnvironmentPrebuild['state'],
  hasLogs: boolean,
  tinted: boolean,
) {
  const emphasizeLogs = state === 'failed' && hasLogs;
  const emphasizeAction = !emphasizeLogs && action === 'start' && state === 'idle';
  const actionVariant =
    action === 'cancel' ? ('destructive' as const) : emphasizeAction ? ('default' as const) : ('outline' as const);
  return {
    logsVariant: emphasizeLogs ? ('default' as const) : ('outline' as const),
    logsClass: !emphasizeLogs && tinted ? 'bg-background' : undefined,
    actionVariant,
    actionClass: actionVariant === 'outline' && tinted ? 'bg-background' : undefined,
  };
}

function prebuildStatusFlags(prebuild: EnvironmentPrebuild, readOnly?: boolean) {
  const action = readOnly ? null : prebuildAction(prebuild);
  const failure = prebuildFailure(prebuild);
  const active = prebuildIsActive(prebuild.state);
  const failed = prebuild.state === 'failed';
  const outdated = prebuild.state === 'idle' && prebuild.activeTemplateSource === 'previous';
  const hasLogs = prebuild.hasImageLogs || prebuild.hasTemplateLogs;
  const tinted = active || failed || outdated || prebuild.state === 'unknown';
  return {
    action,
    failure,
    outdated,
    hasLogs,
    showStage: Boolean((active || failed) && prebuild.stage),
    showFailureDetail: Boolean(failure && (!isGenericPrebuildFailure(failure) || !hasLogs)),
    surfaceClass: prebuildSurfaceClass(prebuild.state, outdated),
    ...prebuildButtonStyles(action, prebuild.state, hasLogs, tinted),
  };
}

function PrebuildStatusBar({
  prebuild,
  readOnly,
  busy,
  error,
  onOpen,
  onAction,
}: {
  prebuild: EnvironmentPrebuild;
  readOnly?: boolean;
  busy: boolean;
  error: boolean;
  onOpen: () => void;
  onAction: (action: PrebuildAction) => void;
}) {
  const { msg } = useI18n();
  const flags = prebuildStatusFlags(prebuild, readOnly);
  const detailsLabel = flags.hasLogs
    ? msg('environmentPrebuild.viewLogs', 'Logs')
    : msg('environmentPrebuild.details', 'Details');
  return (
    <div className={`mt-4 max-w-3xl rounded-lg border-[0.5px] px-3 py-2 text-xs ${flags.surfaceClass}`}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 leading-4">
          <PrebuildLabel state={prebuild.state} outdated={flags.outdated} live />
          {flags.showStage && prebuild.stage ? (
            <span className="inline-flex items-center leading-4 text-muted-foreground">
              {prebuildStageLabel(prebuild.stage, msg)}
            </span>
          ) : null}
          <PrebuildTemplateNotice prebuild={prebuild} />
          {prebuild.createdAt ? (
            <span className="inline-flex items-center leading-4 text-muted-foreground">
              <PrebuildTime prebuild={prebuild} />
            </span>
          ) : null}
          {prebuild.createdAt ? (
            <span className="inline-flex items-center leading-4 text-muted-foreground">
              <PrebuildDuration prebuild={prebuild} />
            </span>
          ) : null}
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          <Button type="button" variant={flags.logsVariant} size="xs" className={flags.logsClass} onClick={onOpen}>
            <ScrollText className="size-3.5" strokeWidth={1.5} />
            {detailsLabel}
          </Button>
          {flags.action ? (
            <Button
              type="button"
              variant={flags.actionVariant}
              size="xs"
              className={flags.actionClass}
              disabled={busy}
              onClick={() => onAction(flags.action!)}
            >
              {busy ? <LoaderCircle aria-hidden className="size-3 animate-spin motion-reduce:animate-none" /> : null}
              {prebuildActionLabel(prebuild, flags.action, msg)}
            </Button>
          ) : null}
        </div>
      </div>
      {flags.showFailureDetail ? (
        <button
          type="button"
          onClick={onOpen}
          className="mt-2 flex w-full items-center rounded-md border-[0.5px] border-[var(--red-a5)] bg-background/80 px-2.5 py-1.5 text-left font-mono text-xs text-destructive transition-colors hover:bg-background"
        >
          <span className="min-w-0 truncate">{flags.failure}</span>
        </button>
      ) : null}
      {error ? (
        <p role="alert" className="mt-1.5 text-xs text-destructive">
          {msg('environmentPrebuild.actionFailed', 'Could not complete the request. Try again.')}
        </p>
      ) : null}
    </div>
  );
}
