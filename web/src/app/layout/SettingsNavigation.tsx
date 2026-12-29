import { useState } from 'react';
import { ArrowLeft } from 'lucide-react';
import type { AuthAccount } from '../../shared/auth/api';
import { useI18n } from '../../shared/i18n';
import { useWorkspace } from '../../shared/workspaces/context';
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from '../../shared/ui/accordion';
import {
  SidebarMenu,
  SidebarMenuItem,
  SidebarMenuButton,
  SidebarMenuSub,
  SidebarMenuSubItem,
  SidebarMenuSubButton,
  useSidebar,
} from '../../shared/ui/sidebar';
import { isActivePath, isPlainNavigationClick, navigationHref } from '../../shared/navigation/navigation-paths';
import { navigateSpa } from '../../shared/navigation/spa-navigation';
import { preloadRouteForHref } from '../route-preload';
import { settingsItem, visibleSettingsGroups } from '../../shared/navigation/settings-navigation';
import {
  CompactNavigationGroup,
  SettingsAccess,
  SettingsLocation,
  type NavigationProps,
} from './SettingsNavigationHelpers';

export { CompactNavigationGroup, SettingsAccess, SettingsLocation };

export function SettingsNavigation({
  account,
  currentPath,
  onNavigate,
  returnHref,
}: NavigationProps & {
  account?: AuthAccount | null;
  returnHref: string;
}) {
  const { msg } = useI18n();
  const { activeWorkspaceId, orgUuid } = useWorkspace();
  const { state, isMobile } = useSidebar();
  const compact = state === 'collapsed' && !isMobile;
  const groups = visibleSettingsGroups(account, orgUuid);
  const selected = settingsItem(currentPath);
  const selectedGroupId = selected?.group.id;
  const [expanded, setExpanded] = useState<string[]>([selectedGroupId || 'access']);
  const [followedGroupId, setFollowedGroupId] = useState(selectedGroupId);
  if (selectedGroupId !== followedGroupId) {
    setFollowedGroupId(selectedGroupId);
    if (selectedGroupId) setExpanded([selectedGroupId]);
  }
  const navigate = (href: string) => {
    if (onNavigate) void onNavigate(href);
    else navigateSpa(href);
  };
  return (
    <nav data-sidebar-navigation="settings" aria-label={msg('nav.settingsNavigation', 'Settings navigation')}>
      <SidebarMenu>
        <SidebarMenuItem>
          <SidebarMenuButton
            aria-label={msg('nav.backToApp', 'Back to app')}
            tooltip={msg('nav.backToApp', 'Back to app')}
            onMouseEnter={() => preloadRouteForHref(returnHref)}
            onFocus={() => preloadRouteForHref(returnHref)}
            onClick={() => navigate(returnHref)}
          >
            <ArrowLeft className="size-4" aria-hidden />
            {!compact && <span>{msg('nav.backToApp', 'Back to app')}</span>}
          </SidebarMenuButton>
        </SidebarMenuItem>
      </SidebarMenu>
      {compact ? (
        <SidebarMenu className="mt-3">
          {groups.map((group) => (
            <CompactNavigationGroup
              key={group.id}
              label={msg(group.labelId, group.label)}
              icon={group.icon}
              items={group.children}
              currentPath={currentPath}
              onNavigate={onNavigate}
            />
          ))}
        </SidebarMenu>
      ) : (
        <Accordion
          className="settings-accordion mt-3 gap-2"
          value={expanded}
          onValueChange={(value) => setExpanded(value as string[])}
        >
          {groups.map((group) => {
            const GroupIcon = group.icon;
            return (
              <AccordionItem value={group.id} key={group.id} className="border-0">
                <AccordionTrigger
                  render={
                    <SidebarMenuButton isActive={selected?.group.id === group.id && !expanded.includes(group.id)} />
                  }
                >
                  <GroupIcon className="size-4" aria-hidden />
                  <span className="flex-1 truncate">{msg(group.labelId, group.label)}</span>
                </AccordionTrigger>
                <AccordionContent className="pb-0">
                  <SidebarMenuSub className="mx-0 translate-x-0 border-0 px-0" data-settings-navigation-children="true">
                    {group.children.map((item) => {
                      const ItemIcon = item.icon;
                      const href = navigationHref(item.href, activeWorkspaceId);
                      return (
                        <SidebarMenuSubItem key={item.href}>
                          <SidebarMenuSubButton
                            render={<a href={href} />}
                            onMouseEnter={() => preloadRouteForHref(href)}
                            onFocus={() => preloadRouteForHref(href)}
                            onClick={(event) => {
                              if (!isPlainNavigationClick(event)) return;
                              event.preventDefault();
                              navigate(href);
                            }}
                            aria-current={isActivePath(currentPath, item.href) ? 'page' : undefined}
                            isActive={isActivePath(currentPath, item.href)}
                            title={msg(item.labelId, item.label)}
                          >
                            {ItemIcon && <ItemIcon className="size-4" aria-hidden />}
                            <span className="flex-1 truncate">{msg(item.labelId, item.label)}</span>
                          </SidebarMenuSubButton>
                        </SidebarMenuSubItem>
                      );
                    })}
                  </SidebarMenuSub>
                </AccordionContent>
              </AccordionItem>
            );
          })}
        </Accordion>
      )}
    </nav>
  );
}
