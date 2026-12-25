import { useState } from 'react';
import { ChevronRight, LoaderCircle } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import { DialogContent, DialogHeader, DialogTitle, DialogDescription } from '../../../shared/ui/dialog';
import {
  defaultPrebuildStage,
  isGenericPrebuildFailure,
  prebuildAction,
  prebuildFailure,
  prebuildIsActive,
  prebuildStepState,
  type EnvironmentPrebuild,
  type PrebuildAction as PrebuildActionKind,
  type PrebuildStage,
} from './prebuild';
import {
  PrebuildDuration,
  PrebuildIcon,
  PrebuildLabel,
  PrebuildStateText,
  PrebuildTemplateNotice,
  PrebuildTime,
  prebuildActionLabel,
  prebuildStageLabel,
} from './prebuild-display';
import { EnvironmentPrebuildLogs } from './prebuild-logs';

type PrebuildActions = {
  prebuild: EnvironmentPrebuild;
  readOnly?: boolean;
  busy: boolean;
  error: boolean;
  onAction: (action: PrebuildActionKind) => void;
};

export function EnvironmentPrebuildDialog({
  environmentId,
  workspaceId,
  ...actions
}: PrebuildActions & {
  environmentId: string;
  workspaceId: string;
}) {
  const { msg } = useI18n();
  const { prebuild } = actions;
  return (
    <DialogContent className="environment-prebuild-panel flex h-[min(640px,85dvh)] flex-col gap-0 overflow-hidden p-0 text-foreground sm:max-w-4xl">
      <DialogHeader className="shrink-0 px-5 pt-5 pb-3 pr-12">
        <DialogTitle>{msg('environmentPrebuild.title', 'Environment build')}</DialogTitle>
        <DialogDescription className="sr-only">
          {msg('environmentPrebuild.dialogDescription', 'Build status and logs for the saved environment.')}
        </DialogDescription>
      </DialogHeader>
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-t-[0.5px] border-border px-5 py-3">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
          <PrebuildLabel state={prebuild.state} />
          <PrebuildTemplateNotice prebuild={prebuild} />
          <span className="text-muted-foreground">
            <PrebuildTime prebuild={prebuild} />
          </span>
          {prebuild.createdAt ? (
            <span className="text-muted-foreground">
              <PrebuildDuration prebuild={prebuild} />
            </span>
          ) : null}
        </div>
        <PrebuildAction {...actions} />
      </div>
      <PrebuildNotice {...actions} />
      <PrebuildRun
        key={prebuild.jobId || 'current'}
        prebuild={prebuild}
        workspaceId={workspaceId}
        environmentId={environmentId}
      />
    </DialogContent>
  );
}

function PrebuildAction({ prebuild, readOnly, busy, onAction }: PrebuildActions) {
  const { msg } = useI18n();
  const action = prebuildAction(prebuild);
  if (readOnly || !action) return null;
  return (
    <Button
      type="button"
      variant={action === 'cancel' ? 'destructive' : 'outline'}
      size="sm"
      disabled={busy}
      onClick={() => onAction(action)}
    >
      {busy ? <LoaderCircle aria-hidden className="animate-spin motion-reduce:animate-none" /> : null}
      {prebuildActionLabel(prebuild, action, msg)}
    </Button>
  );
}

function PrebuildNotice({ prebuild, error }: PrebuildActions) {
  const { msg } = useI18n();
  const notice =
    prebuild.state === 'unknown'
      ? msg('environmentPrebuild.uncertain', 'The previous result is unconfirmed. Retrying may run it again.')
      : null;
  return (
    <>
      {notice ? <p className="px-5 pb-3 text-xs text-muted-foreground">{notice}</p> : null}
      {error ? (
        <p role="alert" className="px-5 pb-3 text-xs text-destructive">
          {msg('environmentPrebuild.actionFailed', 'Could not complete the request. Try again.')}
        </p>
      ) : null}
    </>
  );
}

function PrebuildRun({
  prebuild,
  environmentId,
  workspaceId,
}: {
  prebuild: EnvironmentPrebuild;
  environmentId: string;
  workspaceId: string;
}) {
  const { msg } = useI18n();
  const [selection, setSelection] = useState<{ stage: PrebuildStage; state: string } | null>(null);
  const stage = selection && selection.state === prebuild.state ? selection.stage : defaultPrebuildStage(prebuild);
  const setStage = (value: PrebuildStage) => setSelection({ stage: value, state: prebuild.state });
  const hasLogs = stage === 'image' ? prebuild.hasImageLogs : prebuild.hasTemplateLogs;
  const failure = stage === (prebuild.stage || 'image') ? prebuildFailure(prebuild) : '';
  return (
    <div className="flex min-h-0 flex-1 flex-col border-t-[0.5px] border-border">
      <div
        aria-label={msg('environmentPrebuild.stages', 'Build stages')}
        className="flex shrink-0 flex-wrap items-center gap-1.5 border-b-[0.5px] border-border bg-muted/20 px-4 py-2"
      >
        {(['image', 'template'] as const).map((value, index) => (
          <div key={value} className="flex items-center gap-1.5">
            {index > 0 ? <ChevronRight className="size-3.5 text-muted-foreground" aria-hidden /> : null}
            <Button
              type="button"
              variant="ghost"
              size="sm"
              aria-pressed={stage === value}
              className={
                stage === value
                  ? 'bg-background text-foreground shadow-[var(--shadow-raised)]'
                  : 'text-muted-foreground'
              }
              onClick={() => setStage(value)}
            >
              <PrebuildIcon state={prebuildStepState(prebuild, value)} />
              {prebuildStageLabel(value, msg)}
              <span className="sr-only">
                <PrebuildStateText state={prebuildStepState(prebuild, value)} />
              </span>
            </Button>
          </div>
        ))}
      </div>
      <section aria-label={prebuildStageLabel(stage, msg)} className="flex min-h-0 min-w-0 flex-1 flex-col">
        {failure && hasLogs && !isGenericPrebuildFailure(failure) ? (
          <p
            role="alert"
            className="max-h-32 shrink-0 overflow-auto whitespace-pre-wrap break-words border-b-[0.5px] border-border bg-[var(--red-a2)] px-4 py-2.5 font-mono text-xs text-destructive"
          >
            {failure}
          </p>
        ) : null}
        {hasLogs && prebuild.jobId ? (
          <EnvironmentPrebuildLogs
            key={stage}
            environmentId={environmentId}
            workspaceId={workspaceId}
            jobId={prebuild.jobId}
            stage={stage}
          />
        ) : failure ? (
          <pre className="min-h-0 flex-1 overflow-auto whitespace-pre-wrap break-words bg-muted/30 p-4 font-mono text-xs leading-relaxed text-destructive">
            {failure}
          </pre>
        ) : (
          <div className="flex min-h-40 flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-sm text-muted-foreground">
            <PrebuildStageNotice prebuild={prebuild} stage={stage} />
          </div>
        )}
      </section>
    </div>
  );
}

const templatePhases: Record<string, [string, string]> = {
  BUILDING_EXT4: ['environmentPrebuild.phase.buildingDisk', 'Building the disk image'],
  DISTRIBUTING: ['environmentPrebuild.phase.distributing', 'Distributing to compute nodes'],
  CREATING_TEMPLATE: ['environmentPrebuild.phase.creating', 'Creating the template'],
};

function PrebuildStageNotice({ prebuild, stage }: { prebuild: EnvironmentPrebuild; stage: PrebuildStage }) {
  const { msg } = useI18n();
  if (!prebuild.jobId && prebuild.state !== 'idle') {
    return <p>{msg('environmentPrebuild.expired', 'Run details are no longer available.')}</p>;
  }
  if (stage === 'image' && prebuild.imageSkipped) {
    return (
      <p>
        {msg(
          'environmentPrebuild.imageSkipped',
          'Only resources changed, so the base image is used to build the template directly.',
        )}
      </p>
    );
  }
  if (stage !== 'template' || prebuild.stage !== 'template') {
    return <p>{msg('environmentPrebuild.noLogs', 'No logs yet.')}</p>;
  }
  const phase = templatePhases[prebuild.message];
  return (
    <>
      {prebuildIsActive(prebuild.state) && prebuild.message ? (
        <p className="text-foreground">
          {msg('environmentPrebuild.currentPhase', 'Current phase: {phase}', {
            phase: phase ? msg(phase[0], phase[1]) : prebuild.message,
          })}
        </p>
      ) : null}
      <p>{msg('environmentPrebuild.logsUnsupported', 'Logs are unavailable for this stage.')}</p>
    </>
  );
}
