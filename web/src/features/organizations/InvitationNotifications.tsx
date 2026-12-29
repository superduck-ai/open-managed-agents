import { Suspense, lazy, useCallback, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Bell } from 'lucide-react';
import { useAuth } from '../../shared/auth/context';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { OptionalLazyBoundary } from '../../shared/ui/optional-lazy-boundary';
import { listInvitations } from './api';

const loadInteractiveNotifications = () => import('./InvitationNotificationsInteractive');

const LazyInvitationNotificationsInteractive = lazy(() =>
  loadInteractiveNotifications().then((module) => ({ default: module.InvitationNotificationsInteractive })),
);

export function InvitationNotifications() {
  const { account, status } = useAuth();
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const [activated, setActivated] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const query = useQuery({
    queryKey: ['invitations', account?.uuid],
    queryFn: listInvitations,
    enabled: status === 'authenticated',
    retry: false,
    refetchInterval: 60000,
  });
  const count = query.data?.data.length;
  const refetch = useCallback(() => query.refetch(), [query]);
  const triggerLabel =
    count === undefined
      ? msg('invitations.title', 'Organization invitations')
      : msg('invitations.pendingCount', 'Invitations, {count} pending', { count });

  const handleOpenChange = useCallback(
    (next: boolean) => {
      if (next) {
        setActivated(true);
        void query.refetch();
      }
      setOpen(next);
    },
    [query],
  );

  return (
    <>
      <Button
        ref={trigger}
        variant="ghost"
        size="icon-sm"
        className="relative"
        aria-label={triggerLabel}
        aria-expanded={open}
        aria-haspopup="dialog"
        onMouseEnter={() => void loadInteractiveNotifications().catch(() => undefined)}
        onFocus={() => void loadInteractiveNotifications().catch(() => undefined)}
        onClick={() => handleOpenChange(!open)}
      >
        <Bell className="size-4" />
        {count !== undefined && count > 0 && (
          <span className="console-invitation-count" aria-hidden>
            {count > 99 ? '99+' : count}
          </span>
        )}
      </Button>
      {activated && (
        <OptionalLazyBoundary>
          <Suspense fallback={null}>
            <LazyInvitationNotificationsInteractive
              open={open}
              onOpenChange={handleOpenChange}
              triggerRef={trigger}
              invitations={query.data?.data}
              count={count}
              isLoading={query.isLoading}
              isError={query.isError}
              refetch={refetch}
            />
          </Suspense>
        </OptionalLazyBoundary>
      )}
    </>
  );
}
