import { expect, test } from 'bun:test';
import {
  duplicateOrganizationNames,
  filterOrganizations,
  matchesOrganizationQuery,
  menuOrganizationPreview,
  mergeOrganizationPickerItems,
  normalizeOrganizationSearchQuery,
  organizationNameParts,
  organizationPickerRemainder,
  organizationPickerResultLimit,
  type OrganizationPickerItem,
} from './organizationPicker';

const items: OrganizationPickerItem[] = [
  { uuid: 'current', name: '集团-总部-财务中心-财务部', access: 'member', role: 'admin' },
  { uuid: 'other', name: '伙伴公司-星河-财务部', access: 'member', role: 'user' },
  ...Array.from({ length: 45 }, (_, index) => ({
    uuid: `shift-${index}`,
    name: `集团-制造部-一号工厂-甲班${index}`,
    access: 'member' as const,
    role: 'admin' as const,
  })),
];

test('组织名保留末级部门，路径包含五级及以下', () => {
  expect(organizationNameParts('集团-业务部-研发平台-平台中心-软件部')).toEqual({
    title: '软件部',
    detail: '平台中心 / 研发平台 / 业务部 / 集团',
  });
  expect(organizationNameParts('综合管理部')).toEqual({ title: '综合管理部', detail: '' });
  expect(organizationNameParts('集团-部门-7')).toEqual({ title: '部门-7', detail: '集团' });
  expect(organizationNameParts('甲班-12')).toEqual({ title: '甲班-12', detail: '' });
});

test('未搜索时列出组织，当前组织排在前面，超出上限才收起', () => {
  const few = filterOrganizations(items.slice(0, 4), '  ', 'current');
  expect(few.searching).toBe(false);
  expect(few.matches.map((item) => item.uuid)).toEqual(['current', 'other', 'shift-0', 'shift-1']);
  expect(few.hiddenCount).toBe(0);
  expect(organizationPickerRemainder(few)).toBe('');

  const result = filterOrganizations(items, '', 'current');
  expect(result.searching).toBe(false);
  expect(result.matches).toHaveLength(organizationPickerResultLimit);
  expect(result.matches[0]?.uuid).toBe('current');
  expect(result.hiddenCount).toBe(items.length - organizationPickerResultLimit);
  expect(organizationPickerRemainder(result)).toBe(`还有 ${result.hiddenCount} 个组织，输入关键词查看。`);
});

test('按完整路径过滤，当前组织排在前面，超出上限的匹配被收起', () => {
  const result = filterOrganizations(items, '财务', 'other');
  expect(result.searching).toBe(true);
  expect(result.matches.map((item) => item.uuid)).toEqual(['other', 'current']);
  expect(result.hiddenCount).toBe(0);

  const shifts = filterOrganizations(items, '甲班', 'current');
  expect(shifts.matches).toHaveLength(organizationPickerResultLimit);
  expect(shifts.hiddenCount).toBe(45 - organizationPickerResultLimit);
  expect(organizationPickerRemainder(shifts)).toBe(`还有 ${shifts.hiddenCount} 个匹配，继续输入以缩小范围。`);
});

test('账号菜单默认只预览当前组织和另外两个', () => {
  const preview = menuOrganizationPreview(items, 'other');
  expect(preview.map((item) => item.uuid)).toEqual(['other', 'current', 'shift-0']);
  expect(menuOrganizationPreview(items.slice(0, 2), 'current')).toHaveLength(2);
});

test('当前处于非成员组织时，菜单预览将其放在首位且总数不超过上限', () => {
  const platformCurrent: OrganizationPickerItem = {
    uuid: 'ext-org',
    name: '外部客户组织',
    access: 'platform_admin',
  };
  const preview = menuOrganizationPreview(items, 'ext-org', platformCurrent);
  expect(preview.map((item) => item.uuid)).toEqual(['ext-org', 'current', 'other']);
  expect(preview[0]?.access).toBe('platform_admin');
  expect(preview[1]?.access).toBe('member');

  const alreadyMember = menuOrganizationPreview(items, 'other', {
    uuid: 'other',
    name: '伙伴公司-星河-财务部',
    access: 'platform_admin',
  });
  expect(alreadyMember.map((item) => item.uuid)).toEqual(['other', 'current', 'shift-0']);
  expect(alreadyMember[0]?.access).toBe('member');
  expect(alreadyMember[0]?.role).toBe('user');
});

test('搜索词规范化修剪空白并将完整大写 UUID 转为小写', () => {
  expect(normalizeOrganizationSearchQuery('  550E8400-E29B-41D4-A716-446655440000  ')).toBe(
    '550e8400-e29b-41d4-a716-446655440000',
  );
  expect(normalizeOrganizationSearchQuery('  Acme Corp  ')).toBe('Acme Corp');
  expect(normalizeOrganizationSearchQuery('   ')).toBe('');
});

test('本地匹配支持按名称模糊匹配或按 UUID 精确匹配', () => {
  const item: OrganizationPickerItem = {
    uuid: '550e8400-e29b-41d4-a716-446655440000',
    name: 'Acme-研发中心',
    access: 'member',
    role: 'admin',
  };
  expect(matchesOrganizationQuery(item, '')).toBe(true);
  expect(matchesOrganizationQuery(item, 'acme')).toBe(true);
  expect(matchesOrganizationQuery(item, '550e8400-e29b-41d4-a716-446655440000')).toBe(true);
  expect(matchesOrganizationQuery(item, '550E8400-E29B-41D4-A716-446655440000')).toBe(true);
  expect(matchesOrganizationQuery(item, '550e8400')).toBe(false);
});

test('合并结果优先保留匹配本地成员与当前组织，再按 UUID 去重追加远端组织', () => {
  const localMembers: OrganizationPickerItem[] = [
    { uuid: 'member-1', name: '星河-财务部', access: 'member', role: 'admin' },
    { uuid: 'member-2', name: '星河-人事部', access: 'member', role: 'user' },
  ];
  const platformCurrent: OrganizationPickerItem = {
    uuid: 'ext-current',
    name: '客户-财务部',
    access: 'platform_admin',
  };
  const remoteForty = Array.from({ length: 40 }, (_, index) => ({
    uuid: `remote-${index}`,
    name: `外部-财务部${index}`,
  }));
  const merged = mergeOrganizationPickerItems(
    localMembers,
    [{ uuid: 'member-1', name: '星河-财务部' }, ...remoteForty],
    platformCurrent,
    '财务',
  );
  expect(merged[0]).toEqual(platformCurrent);
  expect(merged[1]).toEqual(localMembers[0]);
  expect(merged.some((item) => item.uuid === 'member-2')).toBe(false);
  expect(merged.filter((item) => item.uuid === 'member-1')).toHaveLength(1);
  expect(merged).toHaveLength(42);
  expect(merged[2]).toEqual({ uuid: 'remote-0', name: '外部-财务部0', access: 'platform_admin' });
});

test('远端返回改名或通配符命中的同 UUID 成员时仍保留成员身份与原角色', () => {
  const localMembers: OrganizationPickerItem[] = [
    { uuid: 'current', name: '当前旧名组织', access: 'member', role: 'admin' },
    { uuid: 'member-renamed', name: '成员旧名组织', access: 'member', role: 'user' },
  ];
  const mergedByRename = mergeOrganizationPickerItems(
    localMembers,
    [
      { uuid: 'ext-1', name: '外部新名组织' },
      { uuid: 'member-renamed', name: '成员新名组织' },
      { uuid: 'current', name: '当前新名组织' },
    ],
    localMembers[0],
    '新名',
  );
  expect(mergedByRename).toEqual([
    { uuid: 'current', name: '当前新名组织', access: 'member', role: 'admin' },
    { uuid: 'member-renamed', name: '成员新名组织', access: 'member', role: 'user' },
    { uuid: 'ext-1', name: '外部新名组织', access: 'platform_admin' },
  ]);

  const mergedByWildcard = mergeOrganizationPickerItems(
    localMembers,
    [
      { uuid: 'ext-2', name: '外部组织' },
      { uuid: 'member-renamed', name: '' },
    ],
    localMembers[0],
    '%',
  );
  expect(mergedByWildcard).toEqual([
    { uuid: 'member-renamed', name: '成员旧名组织', access: 'member', role: 'user' },
    { uuid: 'ext-2', name: '外部组织', access: 'platform_admin' },
  ]);
});

test('识别结果列表中的重名组织', () => {
  const duplicates = duplicateOrganizationNames([
    { uuid: '1', name: '研发部', access: 'member', role: 'admin' },
    { uuid: '2', name: '研发部', access: 'platform_admin' },
    { uuid: '3', name: '产品部', access: 'platform_admin' },
  ]);
  expect(duplicates.has('研发部')).toBe(true);
  expect(duplicates.has('产品部')).toBe(false);
});

test('没有匹配时不提示剩余数量', () => {
  const result = filterOrganizations(items, '不存在的部门', 'current');
  expect(result.matches).toEqual([]);
  expect(organizationPickerRemainder(result)).toBe('');
});
