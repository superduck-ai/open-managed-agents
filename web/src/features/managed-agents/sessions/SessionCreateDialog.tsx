import { X } from 'lucide-react';
import { useEffect, useRef, useState, type Dispatch, type FormEvent, type SetStateAction } from 'react';
import { useOptionalAuth } from '../../../shared/auth/context';
import { useI18n } from '../../../shared/i18n';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { Button } from '../../../shared/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '../../../shared/ui/dialog';
import { Input } from '../../../shared/ui/input';
import { Label } from '../../../shared/ui/label';
import { AgentSelectField } from '../agents/AgentSelectField';
import { LockedAgentReferenceField, ManagedSelectField } from '../components/common';
import { BudgetField } from '../resources/budget-field';
import { entityBudgetUsdInput } from '../resources/budget';
import { budgetErrorMessage } from '../resources/budget-errors';
import { ManagedResourceFields } from '../resources/ManagedResourceFields';
import { managedEntityDialogCanSubmit } from '../resources/entity-dialog-ready';
import { initialFormValues } from '../resources/model';
import { useManagedReferenceOptions } from '../resources/useManagedReferenceOptions';
import { ManagedVaultSelectField } from '../resources/vault-select-field';
import type { AgentApiResponse, ManagedEntityFormValues, SessionApiResponse } from '../types';
import { errorMessage } from '../utils';
import { sessionEditErrorMessage } from './sessionEdit';
import {
  executionRuntimeOptions,
  hasSelectableExecutionRuntimes,
  resolveSelectedExecutionRuntime,
} from './sessionExecutionRuntime';

export function SessionCreateDialog({
  title,
  workspaceId,
  lockedAgent,
  entity,
  onClose,
  onSubmit,
}: {
  title: string;
  workspaceId: string;
  lockedAgent?: AgentApiResponse;
  entity?: SessionApiResponse;
  onClose: () => void;
  onSubmit: (values: ManagedEntityFormValues) => Promise<void>;
}) {
  const { msg } = useI18n();
  const [values, setValues] = useState<ManagedEntityFormValues>(() => ({
    ...initialFormValues('sessions', entity),
    ...(lockedAgent ? { agentId: lockedAgent.id } : {}),
  }));
  const editing = Boolean(entity);
  const references = useManagedReferenceOptions(workspaceId, !editing || values.vaultIds.length > 0);
  const harness = useSessionHarnessSelection(editing, references.environments, values.environmentId, setValues);
  const referenceError = editing ? null : references.error;
  const [acknowledged, setAcknowledged] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const submittingRef = useRef(false);
  useEffect(() => {
    const firstEnvironmentId = references.environments[0]?.id;
    if (firstEnvironmentId)
      setValues((current) => (current.environmentId ? current : { ...current, environmentId: firstEnvironmentId }));
  }, [references.environments]);
  const patch = (changes: Partial<ManagedEntityFormValues>) => setValues((current) => ({ ...current, ...changes }));
  const titleTooLong = values.name !== values.originalSessionTitle && Array.from(values.name.trim()).length > 500;
  const canSubmit =
    !referenceError &&
    !titleTooLong &&
    managedEntityDialogCanSubmit('sessions', values, {
      submitting,
      loadingOptions: references.loading,
      editing,
      vaultAcknowledged: acknowledged,
    });
  const close = () => {
    if (!submittingRef.current) onClose();
  };
  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSubmit || submittingRef.current) return;
    submittingRef.current = true;
    setSubmitting(true);
    setSubmitError(null);
    try {
      await onSubmit(values);
    } catch (error) {
      setSubmitError(editing ? sessionEditErrorMessage(error, msg) : errorMessage(error));
    } finally {
      submittingRef.current = false;
      setSubmitting(false);
    }
  };
  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent
        showCloseButton={false}
        className="session-create-dialog flex max-h-[calc(100dvh-2rem)] flex-col gap-0 p-0 sm:max-w-[640px]"
      >
        <form onSubmit={submit} className="flex min-h-0 flex-col" data-testid="session-create-form">
          <DialogHeader className="relative px-6 pb-5 pt-6 sm:px-8 sm:pt-7">
            <DialogTitle className="pr-8 text-xl font-semibold">{title}</DialogTitle>
            <DialogDescription>
              {editing
                ? msg('managedAgents.sessions.editDescription', 'Update the settings for this session.')
                : msg(
                    'managedAgents.sessions.setupDescription',
                    'Set up an instance of your agent in its environment.',
                  )}
            </DialogDescription>
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              className="absolute right-5 top-5 text-muted-foreground hover:text-foreground sm:right-6 sm:top-6"
              aria-label={msg('common.close', 'Close')}
              disabled={submitting}
              onClick={close}
            >
              <X aria-hidden />
            </Button>
          </DialogHeader>
          <div className="subtle-scrollbar min-h-0 flex-1 space-y-5 overflow-y-auto px-6 pb-5 sm:px-8">
            <div className="space-y-2">
              <Label htmlFor="session-create-title">
                {msg('managedAgents.sessions.fieldTitle', 'Title')}{' '}
                <span className="font-normal text-muted-foreground">
                  {msg('managedAgents.common.optionalParen', '(optional)')}
                </span>
              </Label>
              <Input
                id="session-create-title"
                autoFocus
                aria-invalid={titleTooLong}
                aria-describedby={titleTooLong ? 'session-title-error' : undefined}
                spellCheck={false}
                className="h-10 bg-background"
                value={values.name}
                placeholder={msg('managedAgents.sessions.runNamePlaceholder', 'Name this run')}
                disabled={submitting}
                onChange={(event) => patch({ name: event.target.value })}
              />
              {titleTooLong && (
                <p id="session-title-error" className="text-sm text-destructive">
                  {msg(
                    'managedAgents.sessions.errors.titleLength',
                    'Use up to 500 characters for the title, or leave it blank.',
                  )}
                </p>
              )}
            </div>
            <fieldset disabled={submitting} className="min-w-0 space-y-5">
              {!editing && (
                <>
                  {lockedAgent ? (
                    <LockedAgentReferenceField agent={lockedAgent} variant="managed" />
                  ) : (
                    <AgentSelectField
                      workspaceId={workspaceId}
                      value={values.agentId}
                      defaultFirst
                      manage
                      showEmptyHint
                      onChange={(agentId) => patch({ agentId })}
                    />
                  )}
                  <ManagedSelectField
                    label={msg('managedAgents.environments.kindTitle', 'Environment')}
                    manageHref={`/workspaces/${encodeURIComponent(workspaceId)}/environments`}
                    manageLabel={msg('managedAgents.environments.manage', 'Manage environments')}
                    value={values.environmentId}
                    options={references.environments}
                    placeholder={
                      references.loading
                        ? msg('managedAgents.environments.loading', 'Loading environments...')
                        : msg('managedAgents.quickstart.selectEnvironment', 'Select an environment')
                    }
                    onChange={(environmentId) => patch({ environmentId })}
                  />
                  <SessionHarnessField
                    show={harness.show}
                    available={harness.available}
                    cloudEnvironment={harness.cloudEnvironment}
                    value={values.executionRuntime}
                    onChange={(executionRuntime) => patch({ executionRuntime })}
                  />
                </>
              )}
              <ManagedVaultSelectField
                label={msg('managedAgents.credentialVaults.title', 'Credential vaults')}
                optional
                presentation="add"
                readOnly={editing}
                workspaceId={workspaceId}
                selectedIds={values.vaultIds}
                options={references.vaults}
                manageHref={`/workspaces/${encodeURIComponent(workspaceId)}/vaults`}
                manageLabel={msg('managedAgents.credentialVaults.manage', 'Manage credential vaults')}
                acknowledged={acknowledged}
                onAcknowledgedChange={editing ? undefined : setAcknowledged}
                onChange={(vaultIds) => patch({ vaultIds })}
              />
              {!editing && (
                <ManagedResourceFields
                  values={values}
                  onChange={setValues}
                  workspaceId={workspaceId}
                  memoryStores={references.memoryStores}
                />
              )}
              {!entity || entityBudgetUsdInput(entity) ? <BudgetField values={values} onChange={patch} /> : null}
            </fieldset>
            {referenceError ? (
              <Alert variant="destructive">
                <AlertDescription>
                  <p>{referenceError}</p>
                  <Button type="button" variant="outline" size="sm" className="mt-2" onClick={references.retry}>
                    {msg('common.retry', 'Retry')}
                  </Button>
                </AlertDescription>
              </Alert>
            ) : null}
            {submitError && (
              <SessionSubmitError message={submitError} workspaceId={workspaceId} agentId={values.agentId} />
            )}
          </div>
          <DialogFooter className="px-6 pb-6 pt-1 sm:px-8 sm:pb-7">
            <Button type="button" variant="outline" onClick={close} disabled={submitting}>
              {msg('common.cancel', 'Cancel')}
            </Button>
            <Button type="submit" disabled={!canSubmit}>
              {submitting
                ? msg('common.saving', 'Saving...')
                : entity
                  ? msg('common.save', 'Save')
                  : msg('managedAgents.sessions.createLabel', 'Create session')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function useSessionHarnessSelection(
  editing: boolean,
  environments: ReturnType<typeof useManagedReferenceOptions>['environments'],
  environmentId: string,
  setValues: Dispatch<SetStateAction<ManagedEntityFormValues>>,
) {
  const runtimeConfig = useOptionalAuth()?.sessionExecutionRuntimes;
  const show = !editing && hasSelectableExecutionRuntimes(runtimeConfig?.available);
  const selectedEnvironment = environments.find((option) => option.id === environmentId);
  const cloudEnvironment = !selectedEnvironment?.configType || selectedEnvironment.configType === 'cloud';
  useEffect(() => {
    if (!show) return;
    setValues((current) => {
      const next = resolveSelectedExecutionRuntime(
        current.executionRuntime,
        runtimeConfig?.available,
        runtimeConfig?.default,
        cloudEnvironment,
      );
      return current.executionRuntime === next ? current : { ...current, executionRuntime: next };
    });
  }, [cloudEnvironment, runtimeConfig?.available, runtimeConfig?.default, setValues, show]);
  return { show, available: runtimeConfig?.available, cloudEnvironment };
}

function SessionHarnessField({
  show,
  available,
  cloudEnvironment,
  value,
  onChange,
}: {
  show: boolean;
  available?: string[];
  cloudEnvironment: boolean;
  value?: string;
  onChange: (value: string) => void;
}) {
  const { msg } = useI18n();
  if (!show) return null;
  const options = executionRuntimeOptions(available, cloudEnvironment, msg);
  return (
    <div className="space-y-1.5">
      <ManagedSelectField
        label={msg('managedAgents.sessions.harness.label', 'Harness')}
        value={value ?? ''}
        options={options}
        placeholder={msg('managedAgents.sessions.harness.placeholder', 'Select a harness')}
        onChange={onChange}
      />
      {!cloudEnvironment && (
        <p className="text-xs text-muted-foreground">
          {msg('managedAgents.sessions.harness.cloudOnlyHint', 'Cloud Harness requires a cloud environment.')}
        </p>
      )}
    </div>
  );
}

function SessionSubmitError({
  message,
  workspaceId,
  agentId,
}: {
  message: string;
  workspaceId: string;
  agentId: string;
}) {
  const { msg } = useI18n();
  return (
    <Alert variant="destructive">
      <AlertDescription className="space-y-2 [overflow-wrap:anywhere]">
        <p>{budgetErrorMessage(message, msg)}</p>
        {/invalid\s+skill\s+reference/i.test(message) ? (
          <div className="space-y-2 text-xs">
            <p>
              {msg(
                'managedAgents.sessions.invalidSkillReferenceHint',
                'This agent references a deleted or unavailable skill. Edit the agent to remove or replace it before starting a session.',
              )}
            </p>
            {agentId ? (
              <a
                href={`/workspaces/${encodeURIComponent(workspaceId || 'default')}/agents/${encodeURIComponent(agentId)}`}
                className="inline-flex items-center font-medium underline underline-offset-4 hover:opacity-80"
              >
                {msg('managedAgents.sessions.editAgent', 'Edit agent')}
              </a>
            ) : null}
          </div>
        ) : null}
      </AlertDescription>
    </Alert>
  );
}
