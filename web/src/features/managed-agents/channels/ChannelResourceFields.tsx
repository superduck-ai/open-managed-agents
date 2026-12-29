import { useI18n } from '../../../shared/i18n';
import { MemoryStoreSelectField } from '../resources/async-pickers';
import { ManagedVaultSelectField } from '../resources/vault-select-field';
import { channelVaultIds, type ChannelInput } from './api';

export function ChannelResourceFields<T extends ChannelInput>({
  workspaceId,
  value,
  onChange,
}: {
  workspaceId: string;
  value: T;
  onChange: (value: T) => void;
}) {
  const { msg } = useI18n();
  const none = msg('managedAgents.channels.notMounted', '不挂载');
  const vaultIds = channelVaultIds(value);

  return (
    <>
      <MemoryStoreSelectField
        workspaceId={workspaceId}
        label={msg('managedAgents.channels.defaultMemory', '默认 Memory')}
        value={value.memory_store_id ?? ''}
        placeholder={none}
        allOption={{ value: 'none', label: none }}
        clearable
        onChange={(next) => onChange({ ...value, memory_store_id: next || null })}
      />
      <ManagedVaultSelectField
        label={msg('managedAgents.channels.defaultVault', '默认 Vault')}
        optional
        workspaceId={workspaceId}
        selectedIds={vaultIds}
        manageHref={`/workspaces/${encodeURIComponent(workspaceId)}/vaults`}
        manageLabel={msg('managedAgents.credentialVaults.manage', '管理凭据库')}
        onChange={(nextVaultIds) => onChange({ ...value, vault_ids: nextVaultIds, vault_id: null })}
      />
    </>
  );
}
