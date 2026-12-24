import type { I18nContextValue } from '../../shared/i18n/context';

export const organizationPickerResultLimit = 40;
export const organizationMenuPreviewLimit = 3;

const fullUuidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export type OrganizationAccessKind = 'member' | 'platform_admin';

export type OrganizationPickerItem = {
  uuid: string;
  name: string;
  access: OrganizationAccessKind;
  role?: string;
};

export type RemoteOrganizationSummary = {
  uuid: string;
  name: string;
};

export type OrganizationPickerResult = {
  searching: boolean;
  matches: OrganizationPickerItem[];
  hiddenCount: number;
};

export function normalizeOrganizationSearchQuery(raw: string): string {
  const trimmed = raw.trim();
  return fullUuidPattern.test(trimmed) ? trimmed.toLowerCase() : trimmed;
}

export function matchesOrganizationQuery(item: OrganizationPickerItem, normalizedQuery: string): boolean {
  if (!normalizedQuery) return true;
  const lower = normalizedQuery.toLowerCase();
  return item.name.toLowerCase().includes(lower) || item.uuid.toLowerCase() === lower;
}

export function organizationNameParts(name: string) {
  const segments = name
    .split('-')
    .filter((segment) => segment.length > 0)
    .reduce<string[]>((levels, segment) => {
      const previous = levels.at(-1);
      if (previous && /^\d+$/.test(segment)) {
        levels[levels.length - 1] = `${previous}-${segment}`;
        return levels;
      }
      levels.push(segment);
      return levels;
    }, []);
  if (segments.length <= 1) return { title: name, detail: '' };
  return { title: segments[segments.length - 1], detail: segments.slice(0, -1).reverse().join(' / ') };
}

export function menuOrganizationPreview(
  items: OrganizationPickerItem[],
  currentUuid?: string,
  currentPlatformOrg?: OrganizationPickerItem,
) {
  if (currentPlatformOrg && !items.some((item) => item.uuid === currentPlatformOrg.uuid)) {
    return [currentPlatformOrg, ...items].slice(0, organizationMenuPreviewLimit);
  }
  const current = items.find((item) => item.uuid === currentUuid);
  const others = items.filter((item) => item.uuid !== current?.uuid);
  return [...(current ? [current] : []), ...others].slice(0, organizationMenuPreviewLimit);
}

function compareOrganizations(left: OrganizationPickerItem, right: OrganizationPickerItem, currentUuid?: string) {
  if (left.uuid === currentUuid) return -1;
  if (right.uuid === currentUuid) return 1;
  return left.name.localeCompare(right.name, 'zh');
}

export function mergeOrganizationPickerItems(
  localItems: OrganizationPickerItem[],
  remoteItems: RemoteOrganizationSummary[],
  currentOrg: OrganizationPickerItem | undefined,
  normalizedQuery: string,
): OrganizationPickerItem[] {
  const memberByUuid = new Map(localItems.map((item) => [item.uuid, item]));
  const candidates = currentOrg && !memberByUuid.has(currentOrg.uuid) ? [currentOrg, ...localItems] : localItems;
  const prioritized = candidates
    .filter((item) => matchesOrganizationQuery(item, normalizedQuery))
    .sort((left, right) => compareOrganizations(left, right, currentOrg?.uuid));
  const seen = new Set(prioritized.map((item) => item.uuid));
  const remoteMembers: OrganizationPickerItem[] = [];
  const remotePlatformMatches: OrganizationPickerItem[] = [];
  for (const remote of remoteItems) {
    if (!remote.uuid || seen.has(remote.uuid)) continue;
    seen.add(remote.uuid);
    const member = memberByUuid.get(remote.uuid);
    if (member) {
      remoteMembers.push({
        uuid: member.uuid,
        name: remote.name || member.name,
        access: 'member',
        role: member.role,
      });
      continue;
    }
    remotePlatformMatches.push({
      uuid: remote.uuid,
      name: remote.name || remote.uuid,
      access: 'platform_admin',
    });
  }
  const combined = [...prioritized, ...remoteMembers, ...remotePlatformMatches];
  if (!currentOrg) return combined;
  const currentIndex = combined.findIndex((item) => item.uuid === currentOrg.uuid);
  if (currentIndex <= 0) return combined;
  return [combined[currentIndex], ...combined.slice(0, currentIndex), ...combined.slice(currentIndex + 1)];
}

export function duplicateOrganizationNames(items: OrganizationPickerItem[]): Set<string> {
  const counts = new Map<string, number>();
  for (const item of items) {
    counts.set(item.name, (counts.get(item.name) ?? 0) + 1);
  }
  const duplicates = new Set<string>();
  for (const [name, count] of counts) {
    if (count > 1) duplicates.add(name);
  }
  return duplicates;
}

export function filterOrganizations(
  items: OrganizationPickerItem[],
  query: string,
  currentUuid?: string,
): OrganizationPickerResult {
  const normalized = query.trim().toLowerCase();
  const matches = items
    .filter((item) => !normalized || item.name.toLowerCase().includes(normalized))
    .sort((left, right) => compareOrganizations(left, right, currentUuid));
  return {
    searching: normalized.length > 0,
    matches: matches.slice(0, organizationPickerResultLimit),
    hiddenCount: Math.max(0, matches.length - organizationPickerResultLimit),
  };
}

export function organizationPickerRemainder(result: OrganizationPickerResult, msg?: I18nContextValue['msg']) {
  if (result.hiddenCount <= 0) return '';
  if (!result.searching)
    return (
      msg?.(
        'organizations.remaining',
        '{count, plural, one {# more organization.} other {# more organizations.}} Enter a keyword to view them.',
        { count: result.hiddenCount },
      ) ?? `还有 ${result.hiddenCount} 个组织，输入关键词查看。`
    );
  return (
    msg?.(
      'organizations.remainingMatches',
      '{count, plural, one {# more match.} other {# more matches.}} Keep typing to narrow the results.',
      { count: result.hiddenCount },
    ) ?? `还有 ${result.hiddenCount} 个匹配，继续输入以缩小范围。`
  );
}
