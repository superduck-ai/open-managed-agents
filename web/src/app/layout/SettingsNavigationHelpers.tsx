import { useContext, type ReactNode } from 'react';
import { QueryClientContext } from '@tanstack/react-query';
import type { AuthAccount } from '../../shared/auth/api';
import { AuthContext } from '../../shared/auth/context';
import { useI18n } from '../../shared/i18n';
import { useWorkspace } from '../../shared/workspaces/context';
import { localizedWorkspaceName } from '../../shared/workspaces/display-name';
import { SidebarMenuItem, SidebarMenuButton } from '../../shared/ui/sidebar';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '../../shared/ui/dropdown-menu';
import { AccessDenied } from '../../shared/ui/access-denied';
import { isActivePath, isPlainNavigationClick, navigationHref } from '../../shared/navigation/navigation-paths';
import { prefetchRouteDataForHref, preloadRouteForHref } from '../route-preload';
import {
  canAccessSettings,
  currentOrganizationName,
  settingsItem,
  settingScope,
} from '../../shared/navigation/settings-navigation';
import type { IconComponent, NavGroupItem } from '../../shared/navigation/navigation';

export type NavigationProps = { currentPath: string; onNavigate?: (href: string) => void | Promise<void> };

export function CompactNavigationGroup({
  label,
  icon: Icon,
  items,
  currentPath,
  onNavigate,
}: NavigationProps & { label: string; icon: IconComponent; items: NavGroupItem['children'] }) {
  const { msg } = useI18n();
  const { activeWorkspaceId, orgUuid } = useWorkspace();
  const queryClient = useContext(QueryClientContext);
  const auth = useContext(AuthContext);
  const warmHref = (href: string) => {
    preloadRouteForHref(href);
    if (queryClient) {
      prefetchRouteDataForHref(href, {
        queryClient,
        account: auth?.account,
        orgUuid,
        workspaceId: activeWorkspaceId,
      });
    }
  };
  return (
    <SidebarMenuItem>
      <DropdownMenu>
        <DropdownMenuTrigger
          render={
            <SidebarMenuButton
              aria-label={label}
              tooltip={label}
              isActive={items.some((item) => isActivePath(currentPath, item.href))}
            />
          }
        >
          <Icon className="size-4" aria-hidden />
        </DropdownMenuTrigger>
        <DropdownMenuContent side="right" align="start" className="console-navigation-menu min-w-48">
          {items.map((item) => {
            const ItemIcon = item.icon;
            const href = navigationHref(item.href, activeWorkspaceId);
            return (
              <DropdownMenuItem
                key={item.href}
                render={<a href={href} />}
                onMouseEnter={() => warmHref(href)}
                onFocus={() => warmHref(href)}
                onPointerDown={() => warmHref(href)}
                onClick={(event) => {
                  if (onNavigate && isPlainNavigationClick(event)) {
                    event.preventDefault();
                    void onNavigate(href);
                  }
                }}
                aria-current={isActivePath(currentPath, item.href) ? 'page' : undefined}
              >
                {ItemIcon && <ItemIcon className="size-4" aria-hidden />}
                {msg(item.labelId, item.label)}
              </DropdownMenuItem>
            );
          })}
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  );
}

export function SettingsAccess({
  currentPath,
  account,
  children,
}: {
  currentPath: string;
  account?: AuthAccount | null;
  children: ReactNode;
}) {
  const { orgUuid } = useWorkspace();
  const { msg } = useI18n();
  const item = settingsItem(currentPath);
  if (item && !canAccessSettings(item.href, account, orgUuid))
    return (
      <AccessDenied
        title={msg('common.accessDenied', 'Access denied')}
        description={msg('settings.noAccess', 'You do not have permission to manage these organization settings.')}
      />
    );
  return children;
}

export function SettingsLocation({ currentPath, account }: { currentPath: string; account?: AuthAccount | null }) {
  const { msg } = useI18n();
  const { orgUuid, activeWorkspace } = useWorkspace();
  const organizationAccess = useContext(AuthContext)?.organizationAccess;
  const item = settingsItem(currentPath);
  const scope = settingScope(currentPath);
  const name =
    scope === 'personal'
      ? account?.email_address
      : scope === 'organization'
        ? currentOrganizationName(account, organizationAccess, orgUuid)
        : localizedWorkspaceName(activeWorkspace.name, msg);
  return (
    <div className="settings-location">
      <span className="truncate">
        {msg('nav.settings', 'Settings')}
        {item && (
          <>
            {' '}
            / {msg(item.group.labelId, item.group.label)} / {msg(item.labelId, item.label)}
          </>
        )}
      </span>
      <span className="truncate" title={name}>
        {msg(
          `settings.scope.${scope}`,
          scope === 'personal' ? 'Account' : scope === 'organization' ? 'Organization' : 'Workspace',
        )}
        : {name}
      </span>
    </div>
  );
}
