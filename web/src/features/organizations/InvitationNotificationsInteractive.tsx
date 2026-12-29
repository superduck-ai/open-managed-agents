import { useEffect, useState, type RefObject } from 'react';
import { Mail } from 'lucide-react';
import { useOrganizations } from '../../shared/organizations/context';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { Popover, PopoverContent, PopoverTitle } from '../../shared/ui/popover';
import { toast } from '../../shared/ui/sonner';
import type { Invitation } from './api';
import { InvitationDetailsDialog } from './InvitationDetailsDialog';
import { useScopeConfirmation } from './useScopeConfirmation';

const ACCEPTED_TOAST_ID = 'invitation-accepted';

export function InvitationNotificationsInteractive({
  open,
  onOpenChange,
  triggerRef,
  invitations,
  count,
  isLoading,
  isError,
  refetch,
}: {
  open: boolean;
  onOpenChange: (next: boolean) => void;
  triggerRef: RefObject<HTMLButtonElement | null>;
  invitations?: Invitation[];
  count?: number;
  isLoading: boolean;
  isError: boolean;
  refetch: () => Promise<unknown>;
}) {
  const organizations = useOrganizations();
  const confirmation = useScopeConfirmation();
  const { msg } = useI18n();
  const [selected, setSelected] = useState<Invitation | null>(null);
  const [detailsOpen, setDetailsOpen] = useState(false);

  useEffect(
    () => () => {
      toast.dismiss(ACCEPTED_TOAST_ID);
    },
    [],
  );

  const handleResolved = async (action: 'accept' | 'decline' | null, _remaining: number, invitation?: Invitation) => {
    setDetailsOpen(false);
    if (action !== 'accept' || !invitation) return;
    const targetOrgUuid = invitation.organization_uuid;
    const targetOrgName = invitation.organization_name || targetOrgUuid;
    const canSwitch = Boolean(organizations && targetOrgUuid && targetOrgUuid !== organizations.orgUuid);
    toast.success(
      msg('invitations.acceptedToast', 'Joined {organization}.', { organization: targetOrgName }),
      canSwitch
        ? {
            id: ACCEPTED_TOAST_ID,
            duration: 8000,
            action: {
              label: msg('invitations.switchNow', 'Switch now'),
              onClick: () => {
                confirmation.request(() => {
                  void organizations?.switchOrganization(targetOrgUuid).catch(() => false);
                });
              },
            },
          }
        : { id: ACCEPTED_TOAST_ID },
    );
  };

  return (
    <>
      <Popover open={open} onOpenChange={onOpenChange}>
        <PopoverContent anchor={triggerRef} align="end" className="w-80 max-w-[calc(100vw-2rem)] p-3">
          <PopoverTitle className="mb-2">{msg('invitations.title', 'Organization invitations')}</PopoverTitle>
          {isLoading && (
            <p role="status" className="py-4 text-center text-xs text-muted-foreground">
              {msg('invitations.loading', 'Loading invitations…')}
            </p>
          )}
          {isError ? (
            <div role="alert" className="space-y-2 py-2 text-xs text-muted-foreground">
              <p>{msg('invitations.loadFailed', 'Invitations could not be loaded.')}</p>
              <Button variant="ghost" size="sm" onClick={() => void refetch()}>
                {msg('common.retry', 'Retry')}
              </Button>
            </div>
          ) : (
            invitations?.map((invitation) => (
              <Button
                key={invitation.id}
                variant="ghost"
                className="h-auto min-h-12 w-full justify-start gap-3 whitespace-normal text-left"
                onClick={() => {
                  onOpenChange(false);
                  setSelected(invitation);
                  setDetailsOpen(true);
                }}
              >
                <Mail className="size-4 shrink-0" />
                <span className="min-w-0">
                  <span className="block truncate">{invitation.organization_name}</span>
                  <span className="block text-xs font-normal text-muted-foreground">
                    {msg('invitations.joinOrganization', 'Invitation to join the organization')}
                  </span>
                </span>
              </Button>
            ))
          )}
          {!isLoading && !isError && count === 0 && (
            <p className="py-4 text-center text-xs text-muted-foreground">
              {msg('invitations.empty', 'No pending invitations.')}
            </p>
          )}
        </PopoverContent>
      </Popover>
      {(detailsOpen || selected) && (
        <InvitationDetailsDialog
          open={detailsOpen}
          onOpenChange={setDetailsOpen}
          onClosed={() => setSelected(null)}
          invitation={selected}
          triggerRef={triggerRef}
          retry={() => void refetch()}
          onResolved={handleResolved}
        />
      )}
      {confirmation.dialog}
    </>
  );
}
