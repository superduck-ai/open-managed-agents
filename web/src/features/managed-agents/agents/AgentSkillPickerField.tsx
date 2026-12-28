import { type QueryClient, useQuery, useQueryClient } from '@tanstack/react-query';
import { Check, ChevronsUpDown, ExternalLink, Plus, X } from 'lucide-react';
import { useCallback, useMemo, useState } from 'react';
import {
  consolePickerScopeKey,
  resolveConsoleOrganizationUuid,
  searchConsoleSkills,
} from '../../../shared/api/console-selector-search';
import { type AsyncResourcePage, useAsyncResourcePicker } from '../../../shared/hooks/use-async-resource-picker';
import { useI18n } from '../../../shared/i18n';
import { skillSourceLabel } from '../../../shared/lib/skill-source';
import { cn } from '../../../shared/lib/utils';
import { AsyncResourceSelect } from '../../../shared/ui/async-resource-select';
import { Badge } from '../../../shared/ui/badge';
import { Button } from '../../../shared/ui/button';
import { useWorkspace } from '../../../shared/workspaces/context';
import { retrieveAgentSkill } from '../api';
import type { CreateAgentInput } from '../types';
import { toRecord } from '../utils';
import {
  listAgentSkillsPage,
  mapAgentSkillOptions,
  type RawSkillItem,
  toAgentSkillOption,
  walkAgentSkillsCatalog,
} from './create-dialog-api';
import { type AgentSkillOption, MAX_AGENT_SKILLS, selectedSkillReferences, toggleSkill } from './create-dialog-model';

const SKILL_PICKER_PAGE_LIMIT = 20;
const BULK_SKILL_HYDRATION_THRESHOLD = 8;
const BULK_SKILL_HYDRATION_PAGE_LIMIT = 100;

function hasFresherNotFoundState(
  queryClient: QueryClient,
  scopeKey: string,
  skillId: string,
  sinceTimestamp: number,
): boolean {
  const state = queryClient.getQueryState(['skill-picker', 'selected', scopeKey, skillId]);
  return (
    state?.status === 'error' &&
    (state.error as { status?: number } | null | undefined)?.status === 404 &&
    state.errorUpdatedAt >= sinceTimestamp
  );
}

type BulkHydratedEntry = {
  option: AgentSkillOption;
  startedAt: number;
};

async function hydrateSkillCatalogSelection(
  queryClient: QueryClient,
  scopeKey: string,
  workspaceId: string,
  targetIds: readonly string[],
  signal?: AbortSignal,
): Promise<ReadonlyMap<string, BulkHydratedEntry>> {
  const remaining = new Set(targetIds);
  const resolved = new Map<string, BulkHydratedEntry>();
  let pageStartedAt = Date.now();
  await walkAgentSkillsCatalog(workspaceId, {
    fetchPage: async (cursor) => {
      const pageKey = ['skill-picker', 'catalog-page', scopeKey, cursor ?? ''] as const;
      const entry = await queryClient.fetchQuery({
        queryKey: pageKey,
        queryFn: async () => {
          const startedAt = Date.now();
          const page = await listAgentSkillsPage(workspaceId, cursor, BULK_SKILL_HYDRATION_PAGE_LIMIT);
          return { page, startedAt };
        },
        staleTime: 60_000,
        retry: false,
      });
      pageStartedAt = entry.startedAt;
      return entry.page;
    },
    onPage: (items) => {
      if (signal?.aborted) return true;
      for (const option of items) {
        if (!remaining.delete(option.id)) continue;
        if (hasFresherNotFoundState(queryClient, scopeKey, option.id, pageStartedAt)) continue;
        resolved.set(option.id, { option, startedAt: pageStartedAt });
        queryClient.setQueryData(['skill-picker', 'selected', scopeKey, option.id], option);
      }
      return remaining.size === 0;
    },
  });
  return resolved;
}

async function retrieveSkillOption(skillId: string, workspaceId: string): Promise<AgentSkillOption> {
  const skill = await retrieveAgentSkill(skillId, workspaceId);
  return toAgentSkillOption(skill) ?? { id: skillId, displayTitle: skillId, latestVersion: 'latest', source: 'custom' };
}

const getSkillId = (skill: AgentSkillOption) => skill.id;
const getSkillLabel = (skill: AgentSkillOption) => skill.displayTitle;

export function AgentSkillPickerField({
  orgUuid: explicitOrgUuid,
  workspaceId,
  draft,
  onChange,
  onCreateSkill,
}: {
  orgUuid?: string;
  workspaceId: string;
  draft: CreateAgentInput;
  onChange: (next: CreateAgentInput) => void;
  onCreateSkill: () => void;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const { orgUuid: workspaceOrgUuid } = useWorkspace();
  const orgUuid = resolveConsoleOrganizationUuid(explicitOrgUuid, workspaceOrgUuid);
  const [open, setOpen] = useState(false);

  const scopeKey = consolePickerScopeKey(orgUuid, workspaceId);
  const selectedSkills = selectedSkillReferences(draft);
  const selectedIds = useMemo(() => selectedSkills.map((reference) => reference.skill_id), [selectedSkills]);
  const useBulkHydration = selectedIds.length > BULK_SKILL_HYDRATION_THRESHOLD;
  const bulkKey = useMemo(() => [...selectedIds].sort().join(','), [selectedIds]);
  const bulkHydrationQuery = useQuery({
    queryKey: ['skill-picker', 'bulk-selected', scopeKey, bulkKey],
    queryFn: ({ signal }) => hydrateSkillCatalogSelection(queryClient, scopeKey, workspaceId, selectedIds, signal),
    enabled: Boolean(workspaceId) && useBulkHydration,
    staleTime: 60_000,
    retry: false,
  });
  const activeBulkMap = useBulkHydration ? bulkHydrationQuery.data : undefined;
  const unresolvedSelectedIds = useMemo(() => {
    if (!activeBulkMap) return selectedIds;
    return selectedIds.filter((id) => {
      const entry = activeBulkMap.get(id);
      return !entry || hasFresherNotFoundState(queryClient, scopeKey, id, entry.startedAt);
    });
  }, [activeBulkMap, queryClient, scopeKey, selectedIds]);

  const listPage = useCallback(
    (page: string | null) => listAgentSkillsPage(workspaceId, page, SKILL_PICKER_PAGE_LIMIT),
    [workspaceId],
  );
  const searchPage = useMemo(() => {
    if (!orgUuid) return undefined;
    return async (query: string, page: string | null): Promise<AsyncResourcePage<AgentSkillOption>> => {
      const response = await searchConsoleSkills<RawSkillItem>(orgUuid, workspaceId, {
        query,
        page,
        limit: SKILL_PICKER_PAGE_LIMIT,
      });
      return {
        data: mapAgentSkillOptions(response.data),
        next_page: response.next_page ?? null,
      };
    };
  }, [orgUuid, workspaceId]);
  const retrieveById = useCallback((skillId: string) => retrieveSkillOption(skillId, workspaceId), [workspaceId]);

  const picker = useAsyncResourcePicker({
    scopeKey,
    queryKeyPrefix: ['skill-picker'],
    enabled: open,
    selectedIds: unresolvedSelectedIds,
    hydrateSelected: !useBulkHydration || !bulkHydrationQuery.isPending,
    listPage,
    searchPage,
    retrieveById,
    getId: getSkillId,
    getLabel: getSkillLabel,
    staleTime: 0,
    refetchOnWindowFocus: true,
  });

  const handleToggle = (skillId: string) => {
    const isUnavailable = picker.unavailableSelectedIds.has(skillId);
    const skill = isUnavailable
      ? undefined
      : (picker.items.find((candidate) => candidate.id === skillId) ??
        activeBulkMap?.get(skillId)?.option ??
        picker.resolvedSelectedMap.get(skillId));
    if (skill) {
      onChange(toggleSkill(draft, skill));
      return;
    }
    if (selectedIds.includes(skillId)) {
      onChange({ ...draft, skills: draft.skills.filter((reference) => toRecord(reference)?.skill_id !== skillId) });
    }
  };

  return (
    <>
      {selectedSkills.length ? (
        <div className="mb-2 flex flex-wrap gap-2">
          {selectedSkills.map((reference) => {
            const isUnavailable = picker.unavailableSelectedIds.has(reference.skill_id);
            const resolved = isUnavailable
              ? undefined
              : (activeBulkMap?.get(reference.skill_id)?.option ?? picker.resolvedSelectedMap.get(reference.skill_id));
            const label = resolved?.displayTitle
              ? resolved.displayTitle
              : isUnavailable
                ? `${reference.skill_id} (${msg('managedAgents.agents.detail.skillUnavailableBadge', 'Unavailable')})`
                : reference.skill_id;
            return (
              <Badge key={reference.skill_id} variant="secondary" className="gap-1.5 py-1 pl-2.5 pr-1">
                <span className="max-w-64 truncate">{label}</span>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  className="size-5 rounded-full"
                  aria-label={msg('managedAgents.agents.createDialog.removeItem', 'Remove {name}', { name: label })}
                  onClick={() => handleToggle(reference.skill_id)}
                >
                  <X className="size-3" aria-hidden />
                </Button>
              </Badge>
            );
          })}
        </div>
      ) : null}
      <AsyncResourceSelect
        ariaLabel={msg('managedAgents.agents.createDialog.addSkill', 'Add skill')}
        mode="multiple"
        picker={picker}
        getId={getSkillId}
        getLabel={getSkillLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        onSelect={handleToggle}
        isOptionDisabled={(skill) => selectedSkills.length >= MAX_AGENT_SKILLS && !selectedIds.includes(skill.id)}
        placeholder={msg('managedAgents.agents.createDialog.addSkill', 'Add skill')}
        triggerClassName="h-9 w-fit justify-start gap-2 border-transparent bg-transparent px-2 text-sm font-normal text-foreground shadow-none hover:bg-accent"
        contentClassName="w-[min(420px,calc(100vw-2rem))]"
        renderTrigger={() => (
          <>
            <Plus className="size-4" aria-hidden />
            {msg('managedAgents.agents.createDialog.addSkill', 'Add skill')}
            <ChevronsUpDown className="ml-auto size-3.5 text-muted-foreground" aria-hidden />
          </>
        )}
        renderOption={(skill, selected) => (
          <>
            <span
              className={cn(
                'flex size-4 shrink-0 items-center justify-center rounded border-[0.5px] border-border',
                selected && 'border-primary bg-primary text-primary-foreground',
              )}
            >
              {selected ? <Check className="size-3" aria-hidden /> : null}
            </span>
            <span className="min-w-0 flex-1">
              <span className="block truncate">{skill.displayTitle}</span>
              <span className="block truncate text-xs text-muted-foreground">
                {`${skillSourceLabel(skill.source, msg) ?? skill.source}  ${skill.id}`}
              </span>
            </span>
          </>
        )}
        messages={{
          searchPlaceholder: msg('managedAgents.agents.createDialog.searchSkills', 'Search skills...'),
          noneExist: msg('managedAgents.agents.createDialog.noSkills', 'No skills found.'),
          noMatch: msg('managedAgents.agents.createDialog.noSkills', 'No skills found.'),
        }}
        footer={
          <div className="border-t-[0.5px] border-border p-1.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="w-full justify-start"
              onClick={() => {
                onCreateSkill();
                picker.reset();
                setOpen(false);
              }}
            >
              <ExternalLink className="size-4" aria-hidden />
              {msg('skills.create', 'Create skill')}
            </Button>
          </div>
        }
      />
    </>
  );
}
