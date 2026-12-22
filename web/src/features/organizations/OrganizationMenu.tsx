import { useI18n } from '../../shared/i18n';
import { useContext, useState } from 'react';
import { ArrowRightLeft } from 'lucide-react';
import { AuthContext } from '../../shared/auth/context';
import { useOrganizations, type OrganizationContextValue } from '../../shared/organizations/context';
import { DropdownMenuItem, DropdownMenuRadioGroup, DropdownMenuRadioItem } from '../../shared/ui/dropdown-menu';
import { toast } from '../../shared/ui/sonner';
import { organizationAccessLabel, platformSwitchErrorMessage } from './api';
import { menuOrganizationPreview, organizationNameParts, type OrganizationPickerItem } from './organizationPicker';
import { OrganizationSwitcher } from './OrganizationSwitcher';
import { useScopeConfirmation } from './useScopeConfirmation';

export function OrganizationMenu() {
  const organizations = useOrganizations();
  return organizations ? <ConnectedOrganizationMenu organizations={organizations} /> : null;
}

function pickerItems(organizations: OrganizationContextValue): OrganizationPickerItem[] {
  return organizations.memberships.flatMap((membership) => {
    const uuid = membership.organization?.uuid;
    if (!uuid) return [];
    return [{ uuid, name: membership.organization?.name || uuid, access: 'member', role: membership.role }];
  });
}

function currentPlatformOrganization(
  organizationAccess: { source: string; organization: { uuid: string; name: string } } | null | undefined,
  orgUuid: string | undefined,
  items: OrganizationPickerItem[],
): OrganizationPickerItem | undefined {
  if (organizationAccess?.source !== 'platform_admin') return undefined;
  const uuid = organizationAccess.organization.uuid;
  if (!uuid || (orgUuid && orgUuid !== uuid) || items.some((item) => item.uuid === uuid)) return undefined;
  return { uuid, name: organizationAccess.organization.name || uuid, access: 'platform_admin' };
}

function ConnectedOrganizationMenu({ organizations }: { organizations: OrganizationContextValue }) {
  const { msg } = useI18n();
  const auth = useContext(AuthContext);
  const [switcherOpen, setSwitcherOpen] = useState(false);
  const confirmation = useScopeConfirmation();
  const items = pickerItems(organizations);
  const currentPlatformOrg = currentPlatformOrganization(auth?.organizationAccess, organizations.orgUuid, items);
  const currentOrg = currentPlatformOrg ?? items.find((item) => item.uuid === organizations.orgUuid);
  const canSearchAll = Boolean(
    auth?.platformAccess?.permissions.includes('platform:access') && organizations.enterOrganization,
  );
  const preview = menuOrganizationPreview(items, organizations.orgUuid, currentPlatformOrg);

  const performSwitch = async (item: OrganizationPickerItem) => {
    if (item.access === 'member') {
      void organizations.switchOrganization(item.uuid);
      return;
    }
    try {
      const ok = await organizations.enterOrganization?.(item.uuid);
      if (!ok) toast.error(platformSwitchErrorMessage(undefined, msg));
    } catch (cause) {
      toast.error(platformSwitchErrorMessage(cause, msg));
    }
  };

  const selectOrganization = (item: OrganizationPickerItem) => {
    setSwitcherOpen(false);
    confirmation.request(() => {
      void performSwitch(item);
    });
  };

  return (
    <>
      <DropdownMenuRadioGroup value={organizations.orgUuid ?? ''}>
        {preview.map((item) => {
          const parts = organizationNameParts(item.name);
          return (
            <DropdownMenuRadioItem
              key={item.uuid}
              value={item.uuid}
              closeOnClick={false}
              disabled={organizations.switching}
              onClick={() => {
                if (item.uuid !== organizations.orgUuid) selectOrganization(item);
              }}
            >
              <span className="min-w-0 flex-1">
                <span className="block truncate">{parts.title}</span>
                {parts.detail ? (
                  <span className="block truncate text-xs text-muted-foreground">{parts.detail}</span>
                ) : null}
                <span className="block text-xs text-muted-foreground">{organizationAccessLabel(item, msg)}</span>
              </span>
            </DropdownMenuRadioItem>
          );
        })}
      </DropdownMenuRadioGroup>
      {items.some((item) => !preview.includes(item)) || canSearchAll ? (
        <DropdownMenuItem closeOnClick={false} disabled={organizations.switching} onClick={() => setSwitcherOpen(true)}>
          <ArrowRightLeft className="size-4" />
          {msg('organizations.switch', 'Switch organization')}
        </DropdownMenuItem>
      ) : null}
      <OrganizationSwitcher
        open={switcherOpen}
        onOpenChange={setSwitcherOpen}
        items={items}
        currentOrg={currentOrg}
        currentOrgUuid={organizations.orgUuid}
        accountUuid={auth?.account?.uuid}
        canSearchAll={canSearchAll}
        switching={organizations.switching}
        onSelect={selectOrganization}
      />
      {confirmation.dialog}
    </>
  );
}
