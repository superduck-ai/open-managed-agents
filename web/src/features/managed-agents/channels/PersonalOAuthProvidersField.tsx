import { useQuery } from '@tanstack/react-query';
import { ArrowUp, Plus, X } from 'lucide-react';
import { useId } from 'react';
import { OAuthProviderAvatar } from '@/shared/icons/oauth-provider-avatar';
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
  const pairing = value.flatMap((item, index) => (item.trigger === 'pairing' ? [index] : []));
  const pairingSecrets = new Set(pairing.map((index) => selected[index]?.default_secret_name).filter(Boolean));
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Label htmlFor={fieldId}>{msg('managedAgents.channels.pairingProvider', '个人授权')}</Label>
        <Select<string>
          value={null}
          disabled={!available.length}
          onValueChange={(provider) => {
            if (provider) onChange([...value, { provider, trigger: 'on_demand' }]);
          }}
        >
          <SelectTrigger id={fieldId} size="sm" variant="ghost">
            <Plus aria-hidden />
            <SelectValue placeholder={msg('managedAgents.channels.addProvider', '添加 OAuth 客户端')} />
          </SelectTrigger>
          <SelectContent align="end">
            {available.map((p) => (
              <SelectItem key={p.id} value={p.id} label={p.name}>
                <OAuthProviderAvatar logoUrl={p.logo_url} />
                <span className="truncate">{p.name}</span>
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      {value.length > 0 && (
        <>
          <ul className="divide-y-[0.5px] divide-border rounded-lg border-[0.5px] border-input">
            {value.map((item, index) => {
              const name = selected[index]?.name ?? item.provider;
              const previous = pairing[pairing.indexOf(index) - 1];
              return (
                <li key={item.provider} className="flex items-center gap-2 py-2 pr-2 pl-3">
                  <span className="hidden sm:flex">
                    <OAuthProviderAvatar logoUrl={selected[index]?.logo_url} />
                  </span>
                  <span className="min-w-0 flex-1 text-sm wrap-anywhere sm:truncate" title={name}>
                    {name}
                  </span>
                  {previous !== undefined && (
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon-sm"
                      className="text-muted-foreground"
                      aria-label={msg('managedAgents.channels.moveProviderUp', '提前授权 {name}', { name })}
                      onClick={() => {
                        const next = [...value];
                        [next[previous], next[index]] = [next[index], next[previous]];
                        onChange(next);
                      }}
                    >
                      <ArrowUp aria-hidden />
                    </Button>
                  )}
                  <TriggerSelect
                    name={name}
                    value={item.trigger}
                    pairingDisabled={
                      item.trigger !== 'pairing' && pairingSecrets.has(selected[index]?.default_secret_name)
                    }
                    onChange={(trigger) => onChange(value.map((row) => (row === item ? { ...row, trigger } : row)))}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon-sm"
                    className="text-muted-foreground hover:text-destructive"
                    aria-label={msg('managedAgents.channels.removeProvider', '移除 {name}', { name })}
                    onClick={() => onChange(value.filter((row) => row !== item))}
                  >
                    <X aria-hidden />
                  </Button>
                </li>
              );
            })}
          </ul>
          <p className="text-xs text-muted-foreground">
            {pairing.length > 1 && msg('managedAgents.channels.pairingOrder', '首次授权按列表顺序进行。')}
            {msg('managedAgents.channels.personalOAuthHint', '移除客户端不会撤销已有凭据。')}
          </p>
        </>
      )}
      {new Set(names).size < names.length && (
        <p role="alert" className="text-xs text-destructive">
          {msg('managedAgents.channels.providerOverlap', '使用相同环境变量的客户端只能选一个首次授权。')}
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
      <SelectTrigger
        size="sm"
        className="w-36"
        aria-label={msg('managedAgents.channels.triggerLabel', '{name} 授权时机', { name })}
      >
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
