import { useQuery } from '@tanstack/react-query';
import { Trash2 } from 'lucide-react';
import { useId } from 'react';
import { useI18n } from '@/shared/i18n';
import { Button } from '@/shared/ui/button';
import { Label } from '@/shared/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/shared/ui/select';
import { useWorkspace } from '@/shared/workspaces/context';
import { listEnvOAuthProviders } from '../api';
import type { ChannelPersonalOAuthProvider, ChannelPersonalOAuthTrigger } from './api';

export function PersonalOAuthProvidersField({
  workspaceId,
  value,
  onChange,
}: {
  workspaceId: string;
  value: ChannelPersonalOAuthProvider[];
  onChange: (providers: ChannelPersonalOAuthProvider[]) => void;
}) {
  const { orgUuid } = useWorkspace();
  const { msg } = useI18n();
  const fieldId = useId();
  const query = useQuery({
    queryKey: ['env-oauth-providers', orgUuid, workspaceId],
    enabled: Boolean(orgUuid),
    queryFn: () => listEnvOAuthProviders(orgUuid!, workspaceId),
  });
  const options = (query.data ?? []).filter((p) => p.enabled && p.configured && p.default_secret_name);
  const available = options.filter((p) => !value.some((item) => item.provider === p.id));
  const selected = value.map((item) => options.find((p) => p.id === item.provider));
  const names = selected.flatMap((p) => (p ? [p.default_secret_name] : []));
  const hasPairing = value.some((item) => item.trigger === 'pairing');
  return (
    <div className="space-y-2">
      <Label htmlFor={fieldId}>{msg('managedAgents.channels.pairingProvider', '个人授权（私聊和群聊共用）')}</Label>
      {value.map((item, index) => {
        const name = selected[index]?.name ?? item.provider;
        return (
          <div key={item.provider} className="flex flex-wrap items-center gap-2">
            <span className="min-w-0 flex-1 truncate text-sm" title={name}>
              {name}
            </span>
            <TriggerSelect
              name={name}
              value={item.trigger}
              pairingDisabled={hasPairing && item.trigger !== 'pairing'}
              onChange={(trigger) => onChange(value.map((row) => (row === item ? { ...row, trigger } : row)))}
            />
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              aria-label={msg('managedAgents.channels.removeProvider', '移除 {name}', { name })}
              onClick={() => onChange(value.filter((row) => row !== item))}
            >
              <Trash2 />
            </Button>
          </div>
        );
      })}
      <Select<string>
        value={null}
        disabled={!available.length}
        onValueChange={(provider) => {
          if (provider) onChange([...value, { provider, trigger: 'on_demand' }]);
        }}
      >
        <SelectTrigger id={fieldId} className="w-full">
          <SelectValue placeholder={msg('managedAgents.channels.addProvider', '添加 OAuth 客户端')} />
        </SelectTrigger>
        <SelectContent>
          {available.map((p) => (
            <SelectItem key={p.id} value={p.id}>
              {p.name}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <p className="text-xs text-muted-foreground">
        {msg(
          'managedAgents.channels.personalOAuthHint',
          '仅用于工具的环境变量授权。MCP 授权由智能体挂载的服务决定。最多一个客户端可在首次对话时授权。移除客户端不会撤销已有凭据。',
        )}
      </p>
      {value.length > 0 && (
        <p className="text-xs text-muted-foreground">
          {msg(
            'managedAgents.channels.pairingProviderHint',
            '新增按需客户端不会中断已有个人会话。群聊授权卡仅私发给发送者，授权后回复到原群，群成员可见。',
          )}
        </p>
      )}
      {new Set(names).size < names.length && (
        <p role="alert" className="text-xs text-destructive">
          {msg('managedAgents.channels.providerOverlap', '多个客户端使用相同的环境变量。工具调用时请明确指定客户端。')}
        </p>
      )}
      {query.isError && (
        <p role="alert">
          {msg(
            'managedAgents.credentialVaults.credentialDialog.envOAuthProvidersLoadFailed',
            '无法加载 OAuth 服务方。',
          )}
        </p>
      )}
    </div>
  );
}

function TriggerSelect({
  name,
  value,
  pairingDisabled,
  onChange,
}: {
  name: string;
  value: ChannelPersonalOAuthTrigger;
  pairingDisabled: boolean;
  onChange: (trigger: ChannelPersonalOAuthTrigger) => void;
}) {
  const { msg } = useI18n();
  const items = [
    { value: 'pairing', label: msg('managedAgents.channels.firstChat', '首次对话时授权') },
    { value: 'on_demand', label: msg('managedAgents.channels.onDemand', '按需授权') },
  ] as const;
  return (
    <Select<ChannelPersonalOAuthTrigger>
      value={value}
      items={items}
      onValueChange={(next) => {
        if (next) onChange(next);
      }}
    >
      <SelectTrigger aria-label={msg('managedAgents.channels.triggerLabel', '{name} 授权时机', { name })}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {items.map((option) => (
          <SelectItem key={option.value} value={option.value} disabled={pairingDisabled && option.value === 'pairing'}>
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
