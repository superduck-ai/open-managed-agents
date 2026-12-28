import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState, type FormEvent } from 'react';

import { AgentSelectField } from '../managed-agents/agents/AgentSelectField';
import { EnvironmentSelectField } from '../managed-agents/resources/async-pickers';
import { areMemoryAttachesValid } from '../managed-agents/resources/memory-attach';
import { areSessionFileResourcesValid } from '../managed-agents/sessions/file-resource-form';
import type { MemoryAttachFormValue, SessionFileResourceFormValue } from '../managed-agents/types';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '../../shared/ui/dialog';
import { Label } from '../../shared/ui/label';
import { Textarea } from '../../shared/ui/textarea';
import { createEvaluationTask, evaluationError, type EvaluationTaskInput } from './api';
import { DatasetCreateDialog } from './DatasetCreateDialog';
import { EvaluationDatasetSelectField, EvaluationRubricSelectField } from './EvaluationResourceSelects';
import { RubricCreateDialog } from './RubricCreateDialog';
import { taskMountResources, TaskMountFields } from './TaskMountFields';
import { useEvaluationScope } from './useEvaluationScope';

export type EvaluationCreateKind = 'evaluate' | 'dataset' | 'rubric';

export function EvaluationCreateDialog({
  kind,
  open,
  onOpenChange,
}: {
  kind: EvaluationCreateKind | null;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  if (kind === 'dataset') return <DatasetCreateDialog open={open} onOpenChange={onOpenChange} />;
  if (kind === 'rubric') return <RubricCreateDialog open={open} onOpenChange={onOpenChange} />;
  return <TaskDialog open={open} onOpenChange={onOpenChange} />;
}

function TaskDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const { msg } = useI18n();
  const scope = useEvaluationScope();
  const queryClient = useQueryClient();
  const [draft, setDraft] = useState<EvaluationTaskInput>(emptyTask);
  const [selectedAgentName, setSelectedAgentName] = useState('');
  const [vaultIds, setVaultIds] = useState<string[]>([]);
  const [files, setFiles] = useState<SessionFileResourceFormValue[]>([]);
  const [memories, setMemories] = useState<MemoryAttachFormValue[]>([]);
  const [error, setError] = useState('');
  const create = useMutation({
    mutationFn: () =>
      createEvaluationTask(scope.orgUuid, scope.workspaceId, {
        ...draft,
        name: draft.name.trim() || fallbackTaskName(selectedAgentName),
        vault_ids: vaultIds,
        resources: taskMountResources(files, memories),
        focus: draft.focus,
      }),
    onSuccess: async () => {
      setDraft(emptyTask);
      setSelectedAgentName('');
      setVaultIds([]);
      setFiles([]);
      setMemories([]);
      setError('');
      onOpenChange(false);
      await queryClient.invalidateQueries({ queryKey: ['evaluation-tasks', scope.orgUuid, scope.workspaceId] });
    },
    onError: (cause) => setError(evaluationError(cause)),
  });

  function onSubmit(event: FormEvent) {
    event.preventDefault();
    if (!areSessionFileResourcesValid(files) || !areMemoryAttachesValid(memories)) {
      setError(msg('evaluations.resourcesInvalid', 'Finish the resource selection before starting.'));
      return;
    }
    create.mutate();
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="flex max-h-[calc(100vh-4rem)] flex-col gap-0 overflow-hidden p-0 sm:max-w-xl"
        closeButtonDisabled={create.isPending}
      >
        <form className="flex min-h-0 flex-1 flex-col overflow-hidden" onSubmit={onSubmit}>
          <DialogHeader className="px-6 pt-6 pr-12">
            <DialogTitle>{msg('evaluations.createEvaluate', 'New evaluation')}</DialogTitle>
            <DialogDescription>
              {msg(
                'evaluations.createEvaluateHint',
                'Choose an agent and what to score. This run does not change the agent.',
              )}
            </DialogDescription>
          </DialogHeader>
          <div className="grid min-h-0 flex-1 content-start gap-8 overflow-y-auto px-6 py-6">
            <section className="grid gap-5">
              <h3 className="text-sm font-medium">{msg('evaluations.agentConfig', 'Agent')}</h3>
              <AgentSelectField
                workspaceId={scope.workspaceId}
                label={msg('evaluations.agentRequired', 'Agent')}
                ariaLabel={msg('evaluations.agentRequired', 'Agent')}
                placeholder={msg('evaluations.chooseAgent', 'Choose an agent')}
                value={draft.agent_id}
                onChange={(agentId) => setDraft({ ...draft, agent_id: agentId })}
                onSelectAgent={(agent) => setSelectedAgentName(agent?.name ?? '')}
              />
              <EnvironmentSelectField
                workspaceId={scope.workspaceId}
                label={msg('evaluations.environmentRequired', 'Runtime environment')}
                ariaLabel={msg('evaluations.environmentRequired', 'Runtime environment')}
                placeholder={msg('evaluations.chooseEnvironment', 'Choose a runtime environment')}
                emptyMessage={msg('evaluations.emptyEnvironments', 'No environments yet')}
                value={draft.environment_id}
                onChange={(environmentId) => setDraft({ ...draft, environment_id: environmentId })}
              />
              <TaskMountFields
                workspaceId={scope.workspaceId}
                vaultIds={vaultIds}
                files={files}
                memories={memories}
                onVaultIds={setVaultIds}
                onFiles={setFiles}
                onMemories={setMemories}
              />
            </section>
            <section className="grid gap-5">
              <h3 className="text-sm font-medium">{msg('evaluations.evalConfig', 'Evaluation')}</h3>
              <EvaluationDatasetSelectField
                orgUuid={scope.orgUuid}
                workspaceId={scope.workspaceId}
                label={msg('evaluations.datasetRequired', 'Dataset')}
                placeholder={msg('evaluations.chooseDataset', 'Choose a dataset')}
                emptyLabel={msg('evaluations.emptyDatasets', 'No datasets yet')}
                value={draft.dataset_id}
                onChange={(datasetId) => setDraft({ ...draft, dataset_id: datasetId })}
              />
              <EvaluationRubricSelectField
                orgUuid={scope.orgUuid}
                workspaceId={scope.workspaceId}
                label={msg('evaluations.rubricRequired', 'Rubric')}
                placeholder={msg('evaluations.chooseRubric', 'Choose a rubric')}
                emptyLabel={msg('evaluations.emptyRubrics', 'No rubrics yet')}
                value={draft.rubric_id}
                onChange={(rubricId) => setDraft({ ...draft, rubric_id: rubricId })}
              />
              <CountedNote
                id="evaluation-focus"
                label={msg('evaluations.focus', 'What to pay attention to, optional')}
                placeholder={msg(
                  'evaluations.focusPlaceholder',
                  'For example: check whether package prices are accurate.',
                )}
                value={draft.focus ?? ''}
                max={300}
                onChange={(focus) => setDraft({ ...draft, focus })}
              />
            </section>
          </div>
          {error ? <p className="px-6 pb-2 text-sm text-destructive">{error}</p> : null}
          <DialogActions
            className="border-t border-border px-6 py-4"
            pending={create.isPending}
            label={msg('evaluations.startEvaluate', 'Start evaluation')}
          />
        </form>
      </DialogContent>
    </Dialog>
  );
}

const emptyTask: EvaluationTaskInput = {
  name: '',
  mode: 'evaluate',
  agent_id: '',
  environment_id: '',
  dataset_id: '',
  rubric_id: '',
};

function fallbackTaskName(agentName: string) {
  if (!agentName) return '评测任务';
  return `${agentName} 评测`;
}

function CountedNote({
  id,
  label,
  placeholder,
  value,
  max,
  onChange,
}: {
  id: string;
  label: string;
  placeholder: string;
  value: string;
  max: number;
  onChange: (value: string) => void;
}) {
  return (
    <div className="grid gap-2">
      <Label htmlFor={id}>{label}</Label>
      <Textarea
        id={id}
        value={value}
        maxLength={max}
        rows={3}
        placeholder={placeholder}
        onChange={(event) => onChange(event.target.value)}
      />
      <p className="text-right text-xs text-muted-foreground">
        {value.length}/{max}
      </p>
    </div>
  );
}

function DialogActions({ pending, label, className }: { pending: boolean; label: string; className?: string }) {
  const { msg } = useI18n();
  return (
    <DialogFooter className={className}>
      <DialogClose render={<Button type="button" variant="outline" disabled={pending} />}>
        {msg('common.cancel', 'Cancel')}
      </DialogClose>
      <Button type="submit" disabled={pending}>
        {label}
      </Button>
    </DialogFooter>
  );
}
