import { productIcons as navigationIcons } from '@/shared/icons/product-icons';
import type { ComponentType } from 'react';

export type IconComponent = ComponentType<{ className?: string; 'aria-hidden'?: boolean }>;

export type NavLinkItem = {
  type: 'link';
  href: string;
  label: string;
  labelId: string;
  icon?: IconComponent;
};

export type NavGroupItem = {
  type: 'group';
  label: string;
  labelId: string;
  icon: IconComponent;
  children: Array<{
    href: string;
    label: string;
    labelId: string;
    icon?: IconComponent;
  }>;
};

export type NavItem = NavLinkItem | NavGroupItem;

export const consoleNavigation: NavItem[] = [
  { type: 'link', href: '/dashboard', label: 'Overview', labelId: 'nav.overview', icon: navigationIcons.overview },
  {
    type: 'link',
    href: '/quickstart',
    label: 'Quickstart',
    labelId: 'nav.quickstart',
    icon: navigationIcons.quickstart,
  },
  { type: 'link', href: '/agents', label: 'Agents', labelId: 'nav.agents', icon: navigationIcons.agents },
  { type: 'link', href: '/sessions', label: 'Sessions', labelId: 'nav.sessions', icon: navigationIcons.sessions },
  {
    type: 'link',
    href: '/deployments',
    label: 'Deployments',
    labelId: 'nav.deployments',
    icon: navigationIcons.deployments,
  },
  {
    type: 'link',
    href: '/environments',
    label: 'Environments',
    labelId: 'nav.environments',
    icon: navigationIcons.environments,
  },
  {
    type: 'link',
    href: '/evaluations',
    label: 'Evaluation',
    labelId: 'nav.evaluations',
    icon: navigationIcons.evaluations,
  },
  {
    type: 'group',
    label: 'Resources',
    labelId: 'nav.resources',
    icon: navigationIcons.resources,
    children: [
      { href: '/files', label: 'Files', labelId: 'nav.files', icon: navigationIcons.files },
      { href: '/skills', label: 'Skills', labelId: 'nav.skills', icon: navigationIcons.skills },
      { href: '/channels', label: 'Channels', labelId: 'nav.channels', icon: navigationIcons.channels },
      { href: '/identities', label: 'Identities', labelId: 'nav.identities', icon: navigationIcons.identities },
      { href: '/memory-stores', label: 'Memory stores', labelId: 'nav.memoryStores', icon: navigationIcons.memory },
      {
        href: '/credential-vaults',
        label: 'Credential vaults',
        labelId: 'nav.credentialVaults',
        icon: navigationIcons.vaults,
      },
      { href: '/mcp-servers', label: 'MCP Servers', labelId: 'nav.mcpServers', icon: navigationIcons.mcp },
      { href: '/mcp-tunnels', label: 'MCP tunnels', labelId: 'nav.mcpTunnels', icon: navigationIcons.tunnel },
      { href: '/webhooks', label: 'Webhooks', labelId: 'nav.webhooks', icon: navigationIcons.webhooks },
    ],
  },
];

export function sortedResourceNavigation(items: NavGroupItem['children'], locale: string) {
  const order =
    locale === 'zh-CN'
      ? [
          '/files',
          '/skills',
          '/channels',
          '/identities',
          '/memory-stores',
          '/mcp-tunnels',
          '/webhooks',
          '/credential-vaults',
          '/mcp-servers',
        ]
      : [
          '/files',
          '/skills',
          '/channels',
          '/identities',
          '/webhooks',
          '/mcp-tunnels',
          '/mcp-servers',
          '/memory-stores',
          '/credential-vaults',
        ];
  return [...items].sort((left, right) => order.indexOf(left.href) - order.indexOf(right.href));
}
