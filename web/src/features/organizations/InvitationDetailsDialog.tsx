import { useRef, useState, type RefObject } from 'react';
import { useI18n } from '../../shared/i18n';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '../../shared/ui/dialog';
import type { Invitation } from './api';
import { InvitationList } from './InvitationList';

export function InvitationDetailsDialog({
  open,
  onOpenChange,
  onClosed,
  invitation,
  triggerRef,
  retry,
  onResolved,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onClosed: () => void;
  invitation: Invitation | null;
  triggerRef: RefObject<HTMLButtonElement | null>;
  retry: () => void;
  onResolved: (action: 'accept' | 'decline' | null, remaining: number, invitation?: Invitation) => Promise<void>;
}) {
  const { msg } = useI18n();
  const [processing, setProcessing] = useState(false);
  const details = useRef<HTMLDivElement>(null);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!processing) onOpenChange(next);
      }}
      onOpenChangeComplete={(next) => {
        if (!next) onClosed();
      }}
    >
      <DialogContent
        ref={details}
        initialFocus={details}
        closeButtonDisabled={processing}
        finalFocus={triggerRef}
        className="sm:max-w-md"
      >
        <DialogHeader>
          <DialogTitle>{msg('invitations.title', 'Organization invitations')}</DialogTitle>
          <DialogDescription>
            {msg(
              'invitations.stayInOrganization',
              'Accepting an invitation keeps you in the current organization. You can switch organizations later.',
            )}
          </DialogDescription>
        </DialogHeader>
        {invitation && (
          <InvitationList
            onProcessingChange={setProcessing}
            invitations={[invitation]}
            loading={false}
            error={null}
            retry={retry}
            onResolved={onResolved}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}
