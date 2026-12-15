import { afterEach, describe, expect, test } from 'bun:test';
import { resetTestDom } from '../../test/setup';
import {
  chooseWorkspace,
  fallbackOrganization,
  isBusinessQuery,
  readPreference,
  savePreference,
  scopedAccount,
  scopePermissions,
} from './scope';
import { canManageMembers } from '../permissions/members';
import type { AuthAccount } from '../auth/api';

afterEach(() => {
  window.sessionStorage.clear();
  window.localStorage.clear();
});

const account: AuthAccount = {
  uuid: 'account',
  email_address: 'a@example.com',
  default_organization_uuid: 'b',
  permissions: ['members:manage'],
  memberships: [
    { organization: { uuid: 'a' }, role: 'admin', user_id: 'user-a', user_uuid: 'uuid-a' },
    { organization: { uuid: 'b' }, role: 'user', user_id: 'user-b', user_uuid: 'uuid-b' },
  ],
};

describe('组织作用域策略', () => {
  test('无成员组织时不会复用旧组织或伪造默认组织', () => {
    expect(fallbackOrganization({ ...account, memberships: [] }, 'a')).toBeUndefined();
    expect(chooseWorkspace([], 'default')).toBeUndefined();
    expect(chooseWorkspace([{ id: 'custom', name: '自定义', type: 'workspace' }], 'missing')).toBeUndefined();
  });
  test('移除当前组织时优先账号有效默认组织', () => {
    expect(fallbackOrganization(account, 'removed')).toBe('b');
    expect(fallbackOrganization({ ...account, default_organization_uuid: 'removed' }, 'removed')).toBe('a');
  });
  test('保留真实默认工作区身份且优先最近有效工作区', () => {
    const workspaces = [
      { id: 'real-default', name: 'Default', type: 'workspace' as const, is_default: true },
      { id: 'recent', name: 'Recent', type: 'workspace' as const },
    ];
    expect(chooseWorkspace(workspaces, 'removed')?.id).toBe('real-default');
    expect(chooseWorkspace(workspaces, 'recent')?.id).toBe('recent');
  });
  test('组织管理员身份不能泄漏到另一个组织', () => {
    const projected = scopedAccount(account, 'b', {
      id: 'ws',
      type: 'workspace',
      name: 'Workspace',
      effective_role: 'workspace_user',
    });
    expect(canManageMembers(projected)).toBe(false);
    expect(projected?.memberships?.[0].user_id).toBe('user-b');
    expect(projected?.uuid).toBe('account');
    expect(scopePermissions('user', 'workspace_admin')).not.toContain('members:manage');
    expect(scopePermissions('admin', 'workspace_admin')).toContain('members:manage');
  });
  test('未授权或旧角色工作区没有资源权限', () => {
    expect(scopePermissions('admin')).toEqual([]);
    expect(scopePermissions('user', 'workspace_billing')).toEqual([]);
    expect(scopePermissions('user', 'workspace_developer')).toEqual([]);
  });
  test.each(['workspace_user', 'workspace_admin'])('用户切换工作区保留资源权限：%s', (role) => {
    const projected = scopedAccount(account, 'b', {
      id: 'ws-b',
      type: 'workspace',
      name: 'Workspace',
      effective_role: role,
    });
    expect(projected?.permissions).toContain('api:manage');
    expect(projected?.permissions).toContain('workbench:view');
    expect(projected?.permissions).not.toContain('members:manage');
    expect(projected?.permissions).not.toContain('billing:view');
    expect(projected?.permissions?.includes('workspace:members:manage')).toBe(role === 'workspace_admin');
  });
  test('所有业务前缀均被取消且保留账号级查询', () => {
    for (const prefix of [
      'console',
      'files',
      'skills',
      'skill',
      'skillVersions',
      'agent-config',
      'managed-agents',
      'observability',
      'messageBatches',
      'workspace-members',
      'new-feature',
    ])
      expect(isBusinessQuery({ queryKey: [prefix] })).toBe(true);
    expect(isBusinessQuery({ queryKey: ['auth', 'bootstrap'] })).toBe(false);
    expect(isBusinessQuery({ queryKey: ['invitations'] })).toBe(false);
  });
});

test('普通成员使用工作区目录的当前有效角色而不是 Default bootstrap 权限', () => {
  const member = { ...account, permissions: ['workspaces:view', 'members:view'] };
  const scoped = scopedAccount(
    member,
    'b',
    { id: 'custom', type: 'workspace', name: 'Custom', effective_role: 'workspace_admin' },
    {
      source: 'organization_member',
      organization: { uuid: 'b', name: 'B' },
      organization_role: 'user',
      workspace_role: 'workspace_user',
    },
  );
  expect(scoped?.permissions).toContain('workspace:members:manage');
  expect(scoped?.permissions).not.toContain('members:manage');
});

describe('组织与工作区偏好持久化', () => {
  test('保存组织偏好同时写入 sessionStorage 与 localStorage，重开浏览器可从 localStorage 恢复', () => {
    resetTestDom('https://oma.duck.ai/');
    savePreference('account', 'org-b', 'ws-b');
    expect(window.sessionStorage.getItem('oma.organization.account')).toBe('org-b');
    expect(window.localStorage.getItem('oma.organization.account')).toBe('org-b');
    expect(window.localStorage.getItem('oma.workspace.account.org-b')).toBe('ws-b');
    window.sessionStorage.clear();
    expect(readPreference('account')).toBe('org-b');
    expect(readPreference('account', 'org-b')).toBe('ws-b');
  });

  test('当前标签页已有 sessionStorage 组织时优先保留，不被 localStorage 覆盖', () => {
    resetTestDom('https://oma.duck.ai/');
    window.sessionStorage.setItem('oma.organization.account', 'org-tab-1');
    window.localStorage.setItem('oma.organization.account', 'org-tab-2');
    expect(readPreference('account')).toBe('org-tab-1');
  });

  test('storage 属性 getter 抛出 SecurityError 时安全回退不崩溃', () => {
    resetTestDom('https://oma.duck.ai/');
    window.localStorage.setItem('oma.organization.account', 'org-persisted');
    const sessionDescriptor = Object.getOwnPropertyDescriptor(window, 'sessionStorage');
    const localDescriptor = Object.getOwnPropertyDescriptor(window, 'localStorage');
    try {
      Object.defineProperty(window, 'sessionStorage', {
        configurable: true,
        get() {
          throw new DOMException('Blocked', 'SecurityError');
        },
      });
      expect(readPreference('account')).toBe('org-persisted');
      Object.defineProperty(window, 'localStorage', {
        configurable: true,
        get() {
          throw new DOMException('Blocked', 'SecurityError');
        },
      });
      expect(readPreference('account')).toBe('');
      expect(readPreference('account', 'org-persisted')).toBe('');
    } finally {
      if (sessionDescriptor) Object.defineProperty(window, 'sessionStorage', sessionDescriptor);
      if (localDescriptor) Object.defineProperty(window, 'localStorage', localDescriptor);
    }
  });
});
