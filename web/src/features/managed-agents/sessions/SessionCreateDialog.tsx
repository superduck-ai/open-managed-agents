import { X } from 'lucide-react';
import { useCallback, useRef, useState, type FormEvent } from 'react';

import { handleSpaLinkClick } from '../../../shared/navigation/spa-navigation';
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
import { LockedAgentReferenceField } from '../components/common';
import { EnvironmentSelectField } from '../resources/async-pickers';
import { BudgetField } from '../resources/budget-field';
import { entityBudgetUsdInput } from '../resources/budget';
import { budgetErrorMessage } from '../resources/budget-errors';
import { ManagedResourceFields } from '../resources/ManagedResourceFields';
import { managedEntityDialogCanSubmit } from '../resources/entity-dialog-ready';
import { initialFormValues } from '../resources/model';
import { ManagedVaultSelectField } from '../resources/vault-select-field';
import type { AgentApiResponse, ManagedEntityFormValues, SessionApiResponse } from '../types';
import { errorMessage } from '../utils';
import { sessionEditErrorMessage } from './sessionEdit';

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
  const [acknowledged, setAcknowledged] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const submittingRef = useRef(false);
  const patch = useCallback(
    (changes: Partial<ManagedEntityFormValues>) => setValues((current) => ({ ...current, ...changes })),
    [],
  );
  const handleAgentChange = useCallback((agentId: string) => patch({ agentId }), [patch]);
  const handleEnvironmentChange = useCallback((environmentId: string) => patch({ environmentId }), [patch]);
  const titleTooLong = values.name !== values.originalSessionTitle && Array.from(values.name.trim()).length > 500;
  const canSubmit =
    !titleTooLong &&
    managedEntityDialogCanSubmit('sessions', values, {
      submitting,
      loadingOptions: false,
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
                      onChange={handleAgentChange}
                    />
                  )}
                  <EnvironmentSelectField
                    workspaceId={workspaceId}
                    label={msg('managedAgents.environments.kindTitle', 'Environment')}
                    manageHref={`/workspaces/${encodeURIComponent(workspaceId)}/environments`}
                    manageLabel={msg('managedAgents.environments.manage', 'Manage environments')}
                    value={values.environmentId}
                    defaultFirst
                    onChange={handleEnvironmentChange}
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
                  allowMemoryStores
                />
              )}
              {!entity || entityBudgetUsdInput(entity) ? <BudgetField values={values} onChange={patch} /> : null}
            </fieldset>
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
                onClick={(event) =>
                  handleSpaLinkClick(
                    event,
                    `/workspaces/${encodeURIComponent(workspaceId || 'default')}/agents/${encodeURIComponent(agentId)}`,
                  )
                }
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
