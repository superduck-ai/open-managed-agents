import { consoleApi } from '../../shared/api/client';
import type { ManagedEntitySection } from '../managed-agents/types';
import type { I18nContextValue } from '../../shared/i18n/context';
import { consoleNavigation } from '../../shared/navigation/navigation';
import { navigationHref } from '../../shared/navigation/navigation-paths';
import type { SearchRecord } from './search-data';

const managedSources: ManagedEntitySection[] = [
  'sessions',
  'deployments',
  'environments',
  'memory-stores',
  'credential-vaults',
];
type ResourceSource = 'agents' | ManagedEntitySection | 'mcp-servers' | 'files' | 'skills';
const sources: ResourceSource[] = ['agents', ...managedSources, 'mcp-servers', 'files', 'skills'];
const resourceNavigation = consoleNavigation.flatMap((item) => (item.type === 'group' ? item.children : [item]));
const CONSOLE_SEARCH_PER_TYPE_LIMIT = 10;

export function resourceContextLabel(source: string, msg: I18nContextValue['msg']) {
  const item = resourceNavigation.find((entry) => entry.href === `/${source}`);
  return item ? msg(item.labelId, item.label) : source;
}

export type ResourceCursor = Partial<Record<ResourceSource | 'organizations', string | null>>;

type ConsoleSearchApiItem = {
  id: string;
  name: string;
  type: ResourceSource;
};

type ConsoleSearchApiResponse = {
  data: ConsoleSearchApiItem[];
};

function resolveKindFilter(query: string, msg?: I18nContextValue['msg']) {
  if (!msg) {
    return { textQuery: query, types: [] as ResourceSource[] };
  }
  const labels = sources
    .map((source) => ({
      source,
      label: resourceContextLabel(source, msg).trim().toLocaleLowerCase(),
    }))
    .filter((entry) => entry.label.length > 0)
    .sort((a, b) => b.label.length - a.label.length);
  let remaining = query.trim();
  const matchedTypes = new Set<ResourceSource>();
  for (const entry of labels) {
    const escaped = entry.label.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const pattern = new RegExp(`(?:^|\\s)${escaped}(?=$|\\s)`, 'gi');
    if (pattern.test(remaining)) {
      matchedTypes.add(entry.source);
      remaining = remaining.replace(pattern, ' ').replace(/\s+/g, ' ').trim();
    }
  }
  if (matchedTypes.size === 0) {
    return { textQuery: query, types: [] as ResourceSource[] };
  }
  return { textQuery: remaining, types: [...matchedTypes] };
}

export async function searchResourcePage(
  organizationId: string,
  workspaceId: string,
  query: string,
  signal?: AbortSignal,
  msg?: I18nContextValue['msg'],
) {
  const { textQuery, types } = resolveKindFilter(query, msg);
  const params = new URLSearchParams({ limit: String(CONSOLE_SEARCH_PER_TYPE_LIMIT) });
  if (textQuery) {
    params.set('q', textQuery);
  }
  if (types.length > 0) {
    params.set('types', types.join(','));
  }
  const path = `/api/console/organizations/${encodeURIComponent(organizationId)}/workspaces/${encodeURIComponent(workspaceId)}/search?${params.toString()}`;
  const response = await consoleApi<ConsoleSearchApiResponse>(path, {
    signal,
    context: { organizationUuid: organizationId, workspaceId },
  });
  const records: SearchRecord[] = (response.data ?? []).map((item) => ({
    id: item.id,
    name: item.name || item.id,
    context: item.type,
    kind: 'resource',
    icon: resourceNavigation.find((entry) => entry.href === `/${item.type}`)?.icon,
    href: `${navigationHref(`/${item.type}`, workspaceId)}/${encodeURIComponent(item.id)}`,
  }));
  return { records, errors: [] as string[], next: undefined as ResourceCursor | undefined };
}
