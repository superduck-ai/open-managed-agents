import { memoryAttachResources } from '../managed-agents/resources/memory-attach';
import { ManagedVaultSelectField } from '../managed-agents/resources/vault-select-field';
import { sessionFileResourcePayload } from '../managed-agents/sessions/file-resource-form';
import { SessionFileResourcesField } from '../managed-agents/sessions/SessionFileResourcesField';
import type { MemoryAttachFormValue, SessionFileResourceFormValue } from '../managed-agents/types';
import { useI18n } from '../../shared/i18n';

export function TaskMountFields({
  workspaceId,
  vaultIds,
  files,
  memories,
  onVaultIds,
  onFiles,
  onMemories,
}: {
  workspaceId: string;
  enabled?: boolean;
  vaultIds: string[];
  files: SessionFileResourceFormValue[];
  memories: MemoryAttachFormValue[];
  onVaultIds: (ids: string[]) => void;
  onFiles: (files: SessionFileResourceFormValue[]) => void;
  onMemories: (memories: MemoryAttachFormValue[]) => void;
}) {
  const { msg } = useI18n();
  return (
    <div className="grid gap-5">
      <ManagedVaultSelectField
        label={msg('evaluations.vaultsOptional', 'Credential vaults, optional')}
        placeholder={msg('evaluations.chooseVaults', 'Choose one or more credential vaults')}
        presentation="select"
        workspaceId={workspaceId}
        selectedIds={vaultIds}
        onChange={onVaultIds}
      />
      <section className="grid gap-3">
        <div className="grid gap-1">
          <h3 className="text-sm font-medium">{msg('evaluations.resources', 'Resources')}</h3>
          <p className="text-sm text-muted-foreground">
            {msg('evaluations.resourcesHint', 'Mount files or memory stores on the evaluation session.')}
          </p>
        </div>
        <SessionFileResourcesField
          resources={files}
          showHeading={false}
          variant="plain"
          workspaceId={workspaceId}
          onChange={onFiles}
          memoryAttaches={memories}
          onMemoryAttachesChange={onMemories}
        />
      </section>
    </div>
  );
}

export function taskMountResources(files: SessionFileResourceFormValue[], memories: MemoryAttachFormValue[]) {
  return [
    ...files.filter((file) => file.fileId.trim()).map(sessionFileResourcePayload),
    ...memoryAttachResources(memories),
  ];
}
