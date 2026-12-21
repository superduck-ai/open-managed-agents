import { Check, Copy, MoreHorizontal, RefreshCw, Search, Trash2, X } from 'lucide-react';
import { useState } from 'react';
import { copyText } from '@/shared/lib/clipboard';
import { cn } from '@/shared/lib/utils';
import { useI18n } from '../../shared/i18n';
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from '../../shared/ui/accordion';
import { Badge } from '../../shared/ui/badge';
import { Button } from '../../shared/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '../../shared/ui/dropdown-menu';
import { InputGroup, InputGroupAddon, InputGroupButton, InputGroupInput } from '../../shared/ui/input-group';
import type { LLMProvider } from './api';
import { groupCatalogProviders, providerHost, type CatalogGroup, type CatalogModel } from './catalog';
import { formatTokenHint } from './model-capabilities';

const DEFAULT_VISIBLE_MODELS = 10;

type ModelCatalogProps = {
  providers: LLMProvider[];
  models: CatalogModel[];
  query: string;
  isRefreshing: boolean;
  onQueryChange: (query: string) => void;
  onRefresh: () => void;
  onEditProvider: (provider: LLMProvider, initialTab?: 'connection' | 'models') => void;
  onSyncProvider: (provider: LLMProvider) => void;
  onDeleteProvider: (provider: LLMProvider) => void;
};

export function ModelCatalog({
  providers,
  models,
  query,
  isRefreshing,
  onQueryChange,
  onRefresh,
  onEditProvider,
  onSyncProvider,
  onDeleteProvider,
}: ModelCatalogProps) {
  const { msg } = useI18n();
  const [openProviders, setOpenProviders] = useState<string[]>([]);
  const [expandedLimits, setExpandedLimits] = useState<string[]>([]);
  const groups = groupCatalogProviders(providers, models, query);
  const searching = Boolean(query.trim());
  const visibleIds = groups.map((group) => group.provider.id);

  const toggleShowAll = (providerId: string) => {
    setExpandedLimits((current) =>
      current.includes(providerId) ? current.filter((id) => id !== providerId) : [...current, providerId],
    );
  };

  return (
    <div className="space-y-4">
      <CatalogToolbar query={query} isRefreshing={isRefreshing} onQueryChange={onQueryChange} onRefresh={onRefresh} />

      {groups.length === 0 ? (
        <div className="rounded-xl border-[0.5px] border-border bg-card px-4 py-8 text-center text-sm text-muted-foreground">
          {msg('llmModels.noSearchResults', 'No models match this search.')}
        </div>
      ) : (
        <Accordion
          multiple
          className="gap-2.5"
          value={searching ? visibleIds : openProviders}
          onValueChange={(next) => {
            if (!searching) {
              setOpenProviders([...new Set([...openProviders.filter((id) => !visibleIds.includes(id)), ...next])]);
            }
          }}
        >
          {groups.map((group) => (
            <ProviderGroupCard
              key={group.provider.id}
              group={group}
              searching={searching}
              showAll={expandedLimits.includes(group.provider.id)}
              onToggleShowAll={() => toggleShowAll(group.provider.id)}
              onEdit={(tab) => onEditProvider(group.provider, tab)}
              onSync={() => onSyncProvider(group.provider)}
              onDelete={() => onDeleteProvider(group.provider)}
            />
          ))}
        </Accordion>
      )}
    </div>
  );
}

function CatalogToolbar({
  query,
  isRefreshing,
  onQueryChange,
  onRefresh,
}: {
  query: string;
  isRefreshing: boolean;
  onQueryChange: (query: string) => void;
  onRefresh: () => void;
}) {
  const { msg } = useI18n();
  return (
    <div className="flex items-center gap-2">
      <InputGroup className="flex-1 bg-card shadow-none">
        <InputGroupAddon>
          <Search aria-hidden />
        </InputGroupAddon>
        <InputGroupInput
          value={query}
          onChange={(event) => onQueryChange(event.target.value)}
          placeholder={msg('llmModels.searchPlaceholder', 'Search models')}
          aria-label={msg('llmModels.searchPlaceholder', 'Search models')}
        />
        {query ? (
          <InputGroupAddon align="inline-end">
            <InputGroupButton
              type="button"
              size="icon-xs"
              aria-label={msg('llmModels.clearSearch', 'Clear search')}
              onClick={() => onQueryChange('')}
            >
              <X aria-hidden />
            </InputGroupButton>
          </InputGroupAddon>
        ) : null}
      </InputGroup>
      <Button
        type="button"
        size="icon"
        variant="outline"
        aria-label={msg('llmModels.refreshModels', 'Refresh model list')}
        title={msg('llmModels.refreshModels', 'Refresh model list')}
        disabled={isRefreshing}
        onClick={onRefresh}
      >
        <RefreshCw className={cn('size-4', isRefreshing && 'animate-spin')} aria-hidden />
      </Button>
    </div>
  );
}

function ProviderGroupCard({
  group,
  searching,
  showAll,
  onToggleShowAll,
  onEdit,
  onSync,
  onDelete,
}: {
  group: CatalogGroup;
  searching: boolean;
  showAll: boolean;
  onToggleShowAll: () => void;
  onEdit: (tab?: 'connection' | 'models') => void;
  onSync: () => void;
  onDelete: () => void;
}) {
  const { msg } = useI18n();
  const { provider, models, totalCount } = group;
  return (
    <AccordionItem
      value={provider.id}
      data-testid={`llm-provider-group-${provider.id}`}
      className="overflow-hidden rounded-xl border-[0.5px] border-border bg-card transition-colors last:border-b-[0.5px] hover:border-foreground/20"
    >
      <div className="flex items-center gap-2 px-4">
        <div className="min-w-0 flex-1">
          <AccordionTrigger
            aria-label={msg('llmModels.providerGroup', '{provider} models', { provider: provider.name })}
            className="min-h-16 min-w-0 gap-3 py-3.5 hover:no-underline"
          >
            <ProviderHeaderSummary
              provider={provider}
              matchedCount={models.length}
              totalCount={totalCount}
              searching={searching}
            />
          </AccordionTrigger>
        </div>
        <ProviderRowActions
          provider={provider}
          onEdit={() => onEdit('connection')}
          onSync={onSync}
          onDelete={onDelete}
        />
      </div>
      <AccordionContent className="border-t-[0.5px] border-border pb-0">
        <ProviderModelList
          models={models}
          searching={searching}
          showAll={showAll}
          canManage={provider.can_manage}
          onToggleShowAll={onToggleShowAll}
          onConfigureModels={() => onEdit('models')}
        />
      </AccordionContent>
    </AccordionItem>
  );
}

function ProviderHeaderSummary({
  provider,
  matchedCount,
  totalCount,
  searching,
}: {
  provider: LLMProvider;
  matchedCount: number;
  totalCount: number;
  searching: boolean;
}) {
  const { msg } = useI18n();
  const creator = provider.created_by
    ? provider.created_by.name || msg('llmModels.unavailableUser', 'Unavailable user')
    : msg('llmModels.legacyCreator', 'Legacy / system configuration');
  const host = providerHost(provider.base_url);

  return (
    <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-2">
          <span className="truncate text-sm font-medium text-foreground" title={provider.name}>
            {provider.name}
          </span>
          {provider.slug !== provider.name ? (
            <code className="font-mono text-xs font-normal text-muted-foreground">{provider.slug}</code>
          ) : null}
          <span
            aria-hidden
            className={cn(
              'size-1.5 shrink-0 rounded-full',
              totalCount > 0 ? 'bg-[var(--green-9)]' : 'border border-muted-foreground/50',
            )}
          />
        </div>
        <p className="mt-1 flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 text-xs font-normal text-muted-foreground">
          <span className="truncate" title={provider.base_url}>
            {host}
          </span>
          <span aria-hidden className="text-muted-foreground/50">
            ·
          </span>
          <span className="font-mono">•••• {provider.api_key_last4}</span>
          <span aria-hidden className="text-muted-foreground/50">
            ·
          </span>
          <span className="truncate">{creator}</span>
        </p>
      </div>
      <span
        className={cn(
          'shrink-0 text-xs font-normal tabular-nums',
          searching ? 'text-[var(--green-11)]' : 'text-muted-foreground',
        )}
      >
        {searching
          ? msg('llmModels.matchCount', '{matched} / {total}', {
              matched: String(matchedCount),
              total: String(totalCount),
            })
          : msg('llmModels.modelCountLabel', '{count} models', { count: String(totalCount) })}
      </span>
    </div>
  );
}

function ProviderRowActions({
  provider,
  onEdit,
  onSync,
  onDelete,
}: {
  provider: LLMProvider;
  onEdit: () => void;
  onSync: () => void;
  onDelete: () => void;
}) {
  const { msg } = useI18n();
  if (!provider.can_manage) {
    return (
      <Badge
        variant="secondary"
        className="shrink-0 font-normal text-muted-foreground"
        title={msg(
          'llmModels.manageDenied',
          'Only the creator or an organization administrator can manage this provider.',
        )}
      >
        {msg('llmModels.readOnly', 'Read-only')}
      </Badge>
    );
  }
  return (
    <div className="flex shrink-0 items-center gap-1">
      <Button
        type="button"
        variant="outline"
        size="sm"
        aria-label={msg('llmModels.editProviderNamed', 'Edit {provider}', { provider: provider.name })}
        onClick={onEdit}
      >
        {msg('common.edit', 'Edit')}
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger
          render={
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              aria-label={msg('llmModels.moreActionsFor', 'More actions for {provider}', { provider: provider.name })}
            />
          }
        >
          <MoreHorizontal className="size-4" aria-hidden />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="min-w-40">
          <DropdownMenuItem onClick={onSync}>
            <RefreshCw className="size-3.5" aria-hidden />
            {msg('llmModels.syncFromUpstream', 'Sync from upstream')}
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <DropdownMenuItem variant="destructive" onClick={onDelete}>
            <Trash2 className="size-3.5" aria-hidden />
            {msg('common.delete', 'Delete')}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}

function ProviderModelList({
  models,
  searching,
  showAll,
  canManage,
  onToggleShowAll,
  onConfigureModels,
}: {
  models: CatalogModel[];
  searching: boolean;
  showAll: boolean;
  canManage: boolean;
  onToggleShowAll: () => void;
  onConfigureModels: () => void;
}) {
  const { msg } = useI18n();
  if (models.length === 0) {
    return (
      <div
        className="flex items-center justify-between gap-3 px-4 py-4 text-sm text-muted-foreground"
        data-testid="llm-model-empty"
      >
        <span>
          {searching
            ? msg('llmModels.noSearchResults', 'No models match this search.')
            : msg('llmModels.emptyModels', 'No models configured for this provider.')}
        </span>
        {!searching && canManage ? (
          <Button type="button" variant="outline" size="sm" onClick={onConfigureModels}>
            {msg('llmModels.configureModels', 'Configure models')}
          </Button>
        ) : null}
      </div>
    );
  }

  const visible = showAll ? models : models.slice(0, DEFAULT_VISIBLE_MODELS);
  const remaining = models.length - visible.length;

  return (
    <div>
      <ul className="divide-y-[0.5px] divide-border/70 py-1">
        {visible.map((model) => (
          <ModelRow key={`${model.providerId}:${model.id}`} model={model} />
        ))}
      </ul>
      {models.length > DEFAULT_VISIBLE_MODELS ? (
        <div className="flex items-center justify-between border-t-[0.5px] border-border px-4 py-2 text-xs text-muted-foreground">
          <span>
            {msg('llmModels.showingModels', 'Showing {visible} of {total}', {
              visible: String(visible.length),
              total: String(models.length),
            })}
          </span>
          <Button type="button" variant="ghost" size="sm" onClick={onToggleShowAll}>
            {remaining > 0
              ? msg('llmModels.showRemainingModels', 'Show {count} more', { count: String(remaining) })
              : msg('llmModels.showFewerModels', 'Show less')}
          </Button>
        </div>
      ) : null}
    </div>
  );
}

function modelSpecSummary(model: CatalogModel, visionLabel: string): string {
  const parts: string[] = [];
  if (model.contextWindow) {
    parts.push(formatTokenHint(model.contextWindow));
  }
  if (model.inputModalities?.includes('image')) {
    parts.push(visionLabel);
  }
  return parts.join(' · ');
}

function ModelRow({ model }: { model: CatalogModel }) {
  const { msg } = useI18n();
  const [copied, setCopied] = useState(false);
  const spec = modelSpecSummary(model, msg('llmModels.visionBadge', 'Vision'));
  const label = copied ? msg('common.copied', 'Copied') : msg('common.copyId', 'Copy ID');

  const copyId = async () => {
    await copyText(model.qualifiedId);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1400);
  };

  return (
    <li data-testid="llm-model-row">
      <button
        type="button"
        onClick={() => void copyId()}
        aria-label={`${label} ${model.qualifiedId}`}
        className="group flex min-h-10 w-full items-center justify-between gap-3 px-4 py-2 text-left transition-colors hover:bg-accent/60 focus-visible:bg-accent/60 focus-visible:outline-none"
      >
        <div className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
          <span className="break-all font-mono text-sm text-foreground">{model.qualifiedId}</span>
          {model.name ? <span className="break-words text-xs text-muted-foreground">{model.name}</span> : null}
        </div>
        <div className="flex shrink-0 items-center gap-3">
          {spec ? <span className="text-xs text-muted-foreground tabular-nums">{spec}</span> : null}
          <span
            className={cn(
              'inline-flex items-center gap-1 text-xs transition-opacity',
              copied
                ? 'text-[var(--green-11)] opacity-100'
                : 'text-muted-foreground opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100',
            )}
          >
            {copied ? <Check className="size-3.5" aria-hidden /> : <Copy className="size-3.5" aria-hidden />}
            <span>{label}</span>
          </span>
        </div>
      </button>
    </li>
  );
}
