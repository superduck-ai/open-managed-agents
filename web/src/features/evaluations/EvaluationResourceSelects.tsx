import { useCallback, useId, useMemo, useState } from 'react';

import { RESOURCE_ID_PATTERNS, useAsyncResourcePicker } from '../../shared/hooks/use-async-resource-picker';
import { useI18n } from '../../shared/i18n';
import { AsyncResourceSelect } from '../../shared/ui/async-resource-select';
import { Label } from '../../shared/ui/label';
import { listManagedEntities, retrieveManagedEntity } from '../managed-agents/api';
import type { ManagedEntityApiResponse, SessionApiResponse } from '../managed-agents/types';
import {
  type EvaluationDataset,
  type EvaluationRubric,
  getEvaluationDataset,
  listEvaluationDatasets,
  listEvaluationRubrics,
} from './api';

const getDatasetId = (item: EvaluationDataset) => item.id;
const getDatasetLabel = (item: EvaluationDataset) => item.name || item.id;

const getRubricId = (item: EvaluationRubric) => item.id;
const getRubricLabel = (item: EvaluationRubric) => item.name || item.id;

const getSessionId = (item: ManagedEntityApiResponse) => item.id;
const getSessionLabel = (item: ManagedEntityApiResponse) => {
  const title = (item as SessionApiResponse).title;
  return typeof title === 'string' && title.trim() ? title : item.id;
};

export function EvaluationDatasetSelectField({
  orgUuid,
  workspaceId,
  value,
  onChange,
  label,
  ariaLabel,
  placeholder,
  emptyLabel,
  disabled = false,
  clearable = false,
}: {
  orgUuid: string;
  workspaceId: string;
  value: string;
  onChange: (datasetId: string) => void;
  label?: string;
  ariaLabel?: string;
  placeholder: string;
  emptyLabel: string;
  disabled?: boolean;
  clearable?: boolean;
}) {
  const id = useId();
  const [open, setOpen] = useState(false);
  const scopeKey = orgUuid && workspaceId ? `${orgUuid}:${workspaceId}` : '';
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback(
    (page: string | null) => listEvaluationDatasets(orgUuid, workspaceId, page ?? undefined),
    [orgUuid, workspaceId],
  );
  const retrieveById = useCallback(
    (datasetId: string) => getEvaluationDataset(orgUuid, workspaceId, datasetId),
    [orgUuid, workspaceId],
  );

  const picker = useAsyncResourcePicker({
    scopeKey,
    queryKeyPrefix: ['evaluation-dataset-picker'],
    enabled: open,
    selectedIds,
    listPage,
    retrieveById,
    getId: getDatasetId,
    getLabel: getDatasetLabel,
  });

  return (
    <div className="grid gap-2">
      {label ? <Label htmlFor={id}>{label}</Label> : null}
      <AsyncResourceSelect
        id={id}
        ariaLabel={ariaLabel ?? label}
        picker={picker}
        getId={getDatasetId}
        getLabel={getDatasetLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        disabled={disabled}
        clearable={clearable}
        placeholder={placeholder}
        onSelect={onChange}
        onClear={() => onChange('')}
        messages={{ noneExist: emptyLabel }}
      />
    </div>
  );
}

export function EvaluationRubricSelectField({
  orgUuid,
  workspaceId,
  value,
  onChange,
  label,
  ariaLabel,
  placeholder,
  emptyLabel,
  disabled = false,
}: {
  orgUuid: string;
  workspaceId: string;
  value: string;
  onChange: (rubricId: string) => void;
  label?: string;
  ariaLabel?: string;
  placeholder: string;
  emptyLabel: string;
  disabled?: boolean;
}) {
  const id = useId();
  const [open, setOpen] = useState(false);
  const scopeKey = orgUuid && workspaceId ? `${orgUuid}:${workspaceId}` : '';
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback(
    (page: string | null) => listEvaluationRubrics(orgUuid, workspaceId, page ?? undefined),
    [orgUuid, workspaceId],
  );

  const picker = useAsyncResourcePicker({
    scopeKey,
    queryKeyPrefix: ['evaluation-rubric-picker'],
    enabled: open,
    selectedIds,
    listPage,
    getId: getRubricId,
    getLabel: getRubricLabel,
  });

  return (
    <div className="grid gap-2">
      {label ? <Label htmlFor={id}>{label}</Label> : null}
      <AsyncResourceSelect
        id={id}
        ariaLabel={ariaLabel ?? label}
        picker={picker}
        getId={getRubricId}
        getLabel={getRubricLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        disabled={disabled}
        placeholder={placeholder}
        onSelect={onChange}
        messages={{ noneExist: emptyLabel }}
      />
    </div>
  );
}

export function EvaluationSessionSelectField({
  workspaceId,
  value,
  onChange,
  disabled = false,
}: {
  workspaceId: string;
  value: string;
  onChange: (sessionId: string) => void;
  disabled?: boolean;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback(
    (page: string | null) => listManagedEntities('sessions', workspaceId, page),
    [workspaceId],
  );
  const retrieveById = useCallback(
    (sessionId: string) => retrieveManagedEntity('sessions', sessionId, workspaceId),
    [workspaceId],
  );

  const picker = useAsyncResourcePicker({
    scopeKey: workspaceId,
    queryKeyPrefix: ['evaluation-import-session-picker'],
    enabled: open,
    selectedIds,
    listPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.session,
    getId: getSessionId,
    getLabel: getSessionLabel,
  });

  const label = msg('evaluations.chooseSession', 'Choose a session');
  return (
    <AsyncResourceSelect
      ariaLabel={label}
      picker={picker}
      getId={getSessionId}
      getLabel={getSessionLabel}
      selectedIds={selectedIds}
      open={open}
      onOpenChange={setOpen}
      disabled={disabled}
      placeholder={label}
      onSelect={onChange}
      messages={{
        noneExist: msg('evaluations.emptySessions', 'No sessions yet'),
        loadMore: msg('evaluations.loadMoreSessions', 'Load more sessions'),
      }}
    />
  );
}
