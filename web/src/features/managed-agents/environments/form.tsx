import { useEffect, useRef, useState, type FormEvent } from 'react';
import { Play } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { anthropicBetaApi } from '../../../shared/api/anthropic';
import type { EnvironmentApiResponse, EnvironmentEditValues } from '../types';
import {
  environmentErrorMessage,
  hasEnvironmentValidationErrors,
  validateEnvironment,
} from '../resources/environment-model';
import { UnsavedEnvironmentChangesDialog, useUnsavedChangesGuard } from '../resources/environment-form';
import { useEnvironmentOptions } from './data';
import { EnvironmentGeneral, EnvironmentMetadata, EnvironmentNetworking } from './fields';
import { EnvironmentPackages } from './packages';
import { buildSpecKey } from './prebuild';
import { EnvironmentRuntimes } from './runtimes';
import { EnvironmentInitScript, EnvironmentResources, EnvironmentVariables } from './template';
import { environmentDraftKey, environmentFormBody, environmentFormValues, type EnvironmentFormValues } from './model';

async function submitEnvironmentForm(
  entity: EnvironmentApiResponse | undefined,
  values: EnvironmentFormValues,
  initial: EnvironmentFormValues,
  workspaceId: string,
  autoPrebuild: boolean,
) {
  const body = environmentFormBody(values, entity, initial);
  const mutationOptions = autoPrebuild ? undefined : { autoPrebuild: false };
  return entity
    ? anthropicBetaApi.environments.update<EnvironmentApiResponse>(entity.id, body, workspaceId, mutationOptions)
    : anthropicBetaApi.environments.create<EnvironmentApiResponse>(body, workspaceId, mutationOptions);
}

function environmentFormFlags(
  entity: EnvironmentApiResponse | undefined,
  values: EnvironmentFormValues,
  initial: EnvironmentFormValues,
  options: { prebuilds_enabled?: boolean; terminal_enabled?: boolean } | undefined,
  onTrialDraft: ((values: EnvironmentFormValues) => void) | undefined,
) {
  const prebuildsEnabled = options?.prebuilds_enabled === true;
  const terminalEnabled = options?.terminal_enabled === true;
  const readOnly = Boolean(entity?.archived_at || entity?.state === 'archived');
  const dirty = environmentDraftKey(values) !== environmentDraftKey(initial);
  const buildSpecChanged = buildSpecKey(values) !== buildSpecKey(initial);
  const hasBuildSpec = Boolean(buildSpecKey(values));
  return {
    readOnly,
    dirty,
    splitBuildSave: Boolean(entity && prebuildsEnabled && buildSpecChanged),
    splitBuildCreate: Boolean(!entity && prebuildsEnabled && hasBuildSpec),
    canTrialDraft: Boolean(values.hosting === 'cloud' && terminalEnabled && onTrialDraft),
  };
}

export function EnvironmentForm({
  entity,
  workspaceId,
  terminalOpen,
  onSaved,
  onCancel,
  onDraftChange,
  onTrialDraft,
}: {
  entity?: EnvironmentApiResponse;
  workspaceId: string;
  terminalOpen?: boolean;
  onSaved: (entity: EnvironmentApiResponse) => void;
  onCancel: () => void;
  onDraftChange?: (values: EnvironmentEditValues) => void;
  onTrialDraft?: (values: EnvironmentFormValues) => void;
}) {
  const { msg } = useI18n();
  const options = useEnvironmentOptions(workspaceId).data;
  const [initial, setInitial] = useState(() => environmentFormValues(entity));
  const [values, setValues] = useState(initial);
  const [attempted, setAttempted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const submitting = useRef(false);
  const syncedEntity = useRef(entity);
  const flags = environmentFormFlags(entity, values, initial, options, onTrialDraft);
  const { readOnly, dirty } = flags;
  useEffect(() => onDraftChange?.(values), [values, onDraftChange]);
  useEffect(() => {
    if (dirty || syncedEntity.current === entity) return;
    syncedEntity.current = entity;
    const next = environmentFormValues(entity);
    setInitial(next);
    setValues(next);
  }, [entity, dirty]);
  const reset = () => {
    setValues(initial);
    setAttempted(false);
    setError(null);
  };
  const guard = useUnsavedChangesGuard({ dirty, interactionBlocked: busy, onDiscard: entity ? reset : onCancel });
  const errors = attempted
    ? validateEnvironment(values, msg, entity ? initial : undefined)
    : { packages: {}, metadataRows: {} };
  const save = async (autoPrebuild: boolean) => {
    if (submitting.current || readOnly) return;
    setAttempted(true);
    if (hasEnvironmentValidationErrors(validateEnvironment(values, msg, entity ? initial : undefined))) return;
    submitting.current = true;
    setBusy(true);
    setError(null);
    try {
      const result = await submitEnvironmentForm(entity, values, initial, workspaceId, autoPrebuild);
      syncedEntity.current = entity;
      const next = environmentFormValues(result);
      setInitial(next);
      setValues(next);
      setAttempted(false);
      onSaved(result);
    } catch (cause) {
      setError(environmentErrorMessage(cause, entity ? 'update' : 'create', msg));
    } finally {
      submitting.current = false;
      setBusy(false);
    }
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    void save(true);
  };
  const fields = { values, onChange: setValues, errors, readOnly };
  return (
    <>
      <UnsavedEnvironmentChangesDialog
        open={guard.confirmOpen}
        onContinue={guard.continueEditing}
        onDiscard={guard.discard}
      />
      <form className="flex w-full max-w-3xl flex-1 flex-col" onSubmit={submit}>
        <fieldset disabled={busy} className="min-w-0 flex-1 pb-8">
          <EnvironmentGeneral {...fields} creating={!entity} />
          {values.hosting === 'cloud' ? (
            <>
              <EnvironmentRuntimes {...fields} workspaceId={workspaceId} saved={initial.runtimes} />
              <EnvironmentPackages {...fields} />
              <EnvironmentInitScript {...fields} />
              <EnvironmentResources {...fields} workspaceId={workspaceId} />
              <EnvironmentNetworking {...fields} />
              <EnvironmentVariables {...fields} />
            </>
          ) : null}
          <EnvironmentMetadata {...fields} />
        </fieldset>
        {error ? (
          <Alert variant="destructive">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        {!entity ? (
          <EnvironmentCreateFooter
            busy={busy}
            splitBuild={flags.splitBuildCreate}
            onCancel={guard.requestDiscard}
            onSaveOnly={() => void save(false)}
          />
        ) : null}
        {entity && dirty && !readOnly ? (
          <EnvironmentSaveBar
            busy={busy}
            splitBuild={flags.splitBuildSave}
            canTrialDraft={flags.canTrialDraft}
            terminalOpen={terminalOpen}
            onDiscard={reset}
            onTrialDraft={() => onTrialDraft?.(values)}
            onSaveOnly={() => void save(false)}
          />
        ) : null}
      </form>
    </>
  );
}

function EnvironmentCreateFooter({
  busy,
  splitBuild,
  onCancel,
  onSaveOnly,
}: {
  busy: boolean;
  splitBuild: boolean;
  onCancel: () => void;
  onSaveOnly: () => void;
}) {
  const { msg } = useI18n();
  const primaryLabel = busy
    ? msg('common.saving', 'Saving...')
    : splitBuild
      ? msg('environmentPage.createAndBuild', 'Create & build')
      : msg('managedAgents.environments.create', 'Create environment');
  return (
    <div className="sticky bottom-0 z-10 flex shrink-0 justify-end gap-2.5 border-t-[0.5px] border-border bg-background py-3">
      <Button type="button" variant="outline" disabled={busy} onClick={onCancel}>
        {msg('common.cancel', 'Cancel')}
      </Button>
      {splitBuild ? (
        <Button type="button" variant="outline" disabled={busy} onClick={onSaveOnly}>
          {msg('environmentPage.createOnly', 'Create only')}
        </Button>
      ) : null}
      <Button type="submit" disabled={busy}>
        {primaryLabel}
      </Button>
    </div>
  );
}

function EnvironmentSaveBar({
  busy,
  splitBuild,
  canTrialDraft,
  terminalOpen,
  onDiscard,
  onTrialDraft,
  onSaveOnly,
}: {
  busy: boolean;
  splitBuild: boolean;
  canTrialDraft: boolean;
  terminalOpen?: boolean;
  onDiscard: () => void;
  onTrialDraft: () => void;
  onSaveOnly: () => void;
}) {
  const { msg } = useI18n();
  const primaryLabel = busy
    ? msg('common.saving', 'Saving...')
    : splitBuild
      ? msg('environmentPage.saveAndBuild', 'Save & build')
      : msg('common.save', 'Save');
  const positionClass = terminalOpen
    ? 'left-4 translate-x-0 md:left-[calc(var(--console-panel-left,224px)+32px)]'
    : 'left-1/2 -translate-x-1/2 md:left-[calc(50%+var(--sidebar-width,256px)/2)]';
  return (
    <div
      className={`fixed bottom-6 z-30 flex flex-wrap items-center gap-2 rounded-xl border-[0.5px] border-border bg-background p-1.5 pl-3 text-sm shadow-lg transition-[left] duration-220 ease-out motion-reduce:transition-none ${positionClass}`}
    >
      <span className="mr-1">{msg('environmentPage.unsaved', 'Unsaved changes')}</span>
      <Button type="button" size="sm" variant="ghost" disabled={busy} onClick={onDiscard}>
        {msg('common.discard', 'Discard')}
      </Button>
      {canTrialDraft ? (
        <Button type="button" size="sm" variant="outline" disabled={busy} onClick={onTrialDraft}>
          <Play className="size-3.5" strokeWidth={1.5} />
          {msg('environmentTerminal.tryDraft', 'Try draft')}
        </Button>
      ) : null}
      {splitBuild ? (
        <Button type="button" size="sm" variant="outline" disabled={busy} onClick={onSaveOnly}>
          {msg('environmentPage.saveOnly', 'Save only')}
        </Button>
      ) : null}
      <Button type="submit" size="sm" disabled={busy}>
        {primaryLabel}
      </Button>
    </div>
  );
}
