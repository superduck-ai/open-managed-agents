import { expect, test } from 'bun:test';
import { canManageMembers, canViewMembers } from './members';
import { canViewOrganization, canViewWorkspaces } from './organization';

test('unsupported and user roles cannot manage organization members', () => {
  expect(canManageMembers(undefined)).toBe(false);
  for (const role of [
    'user',
    'workspace_admin',
    'owner',
    'primary_owner',
    'membership_admin',
    'billing',
    'developer',
  ]) {
    expect(canManageMembers({ uuid: 'account', memberships: [{ role }] })).toBe(false);
  }
});

test('explicit permissions take precedence over role labels', () => {
  expect(canManageMembers({ uuid: 'account', memberships: [{ role: 'admin' }], permissions: [] })).toBe(false);
  expect(canManageMembers({ uuid: 'account', memberships: [{ role: 'user' }], permissions: ['members:manage'] })).toBe(
    true,
  );
  expect(canManageMembers({ uuid: 'account', memberships: [{ role: 'admin' }] })).toBe(false);
});

test('其他组织的管理员身份不能管理当前组织成员', () => {
  const account = {
    uuid: 'account',
    email_address: 'member@example.com',
    memberships: [
      { role: 'admin', organization: { uuid: 'org_admin' } },
      { role: 'user', organization: { uuid: 'org_member' } },
    ],
  };
  expect(canManageMembers(account, 'org_member')).toBe(false);
  expect(canManageMembers(account, 'unknown')).toBe(false);
  expect(canManageMembers(account, 'org_admin')).toBe(false);
  expect(
    canManageMembers(
      { ...account, effectiveOrganizationUuid: 'org_admin', permissions: ['members:manage'] },
      'org_admin',
    ),
  ).toBe(true);
});

test('canViewMembers checks organization scope and members:view permission', () => {
  expect(canViewMembers(undefined, 'org_a')).toBe(false);
  expect(
    canViewMembers({ uuid: 'acct', effectiveOrganizationUuid: 'org_a', permissions: ['members:view'] }, 'org_a'),
  ).toBe(true);
  expect(
    canViewMembers({ uuid: 'acct', effectiveOrganizationUuid: 'org_a', permissions: ['members:view'] }, 'org_b'),
  ).toBe(false);
});

test('canViewWorkspaces and canViewOrganization check organization scope and read permissions', () => {
  const member = { uuid: 'acct', effectiveOrganizationUuid: 'org_a', permissions: ['workspaces:view', 'members:view'] };
  expect(canViewWorkspaces(undefined, 'org_a')).toBe(false);
  expect(canViewWorkspaces({ uuid: 'acct', effectiveOrganizationUuid: 'org_a', permissions: [] }, 'org_a')).toBe(false);
  expect(canViewWorkspaces(member, 'org_a')).toBe(true);
  expect(canViewWorkspaces(member, 'org_b')).toBe(false);
  expect(canViewOrganization(undefined, 'org_a')).toBe(false);
  expect(canViewOrganization({ uuid: 'acct', effectiveOrganizationUuid: 'org_a', permissions: [] }, 'org_a')).toBe(
    false,
  );
  expect(canViewOrganization(member, 'org_a')).toBe(true);
  expect(canViewOrganization(member, 'org_b')).toBe(false);
});
