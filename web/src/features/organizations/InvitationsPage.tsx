import { useI18n } from '../../shared/i18n';
import { handleSpaLinkClick } from '../../shared/navigation/spa-navigation';
import { BrandLogo } from '@/shared/brand/BrandLogo';
import { useCallback, useEffect, useRef } from 'react';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { useQuery } from '@tanstack/react-query';
import { useAuth } from '../../shared/auth/context';
import { useOrganizations } from '../../shared/organizations/context';
import { loginHrefForReturnTo, returnToFromSearch } from '../../shared/auth/redirects';
import { Button } from '../../shared/ui/button';
import { toast } from '../../shared/ui/sonner';
import { InvitationList } from './InvitationList';
import { InvitationSwitchError, invitationReturnTo, listInvitations, type Invitation } from './api';

export function InvitationsPage() {
  const { msg } = useI18n();
  const { status, refresh } = useAuth();
  const location = useLocation();
  const navigate = useNavigate();
  const redirecting = useRef(false);
  useEffect(() => {
    if (status !== 'anonymous' || redirecting.current) return;
    redirecting.current = true;
    void navigate({ href: loginHrefForReturnTo(location.href), replace: true });
  }, [status, location.href, navigate]);
  return (
    <div className="flex min-h-svh flex-col bg-background text-foreground">
      <header className="flex justify-center px-6 py-8">
        <a
          href="/"
          aria-label="Open Managed Agents"
          className="rounded-sm"
          onClick={(event) => handleSpaLinkClick(event, '/')}
        >
          <BrandLogo decorative className="h-10 w-[119px]" />
        </a>
      </header>
      <main className="flex flex-1 items-center justify-center px-6 pb-24">
        <section
          className="w-full max-w-md space-y-6 text-center text-sm"
          aria-label={msg('invitations.title', 'Organization invitations')}
        >
          {status === 'authenticated' ? (
            <AuthenticatedInvitationsPage />
          ) : status === 'error' ? (
            <div role="alert" className="space-y-3">
              <p>{msg('invitations.auth.loadError', 'Sign-in information could not be loaded.')}</p>
              <Button onClick={() => void refresh().catch(() => undefined)}>{msg('common.retry', 'Retry')}</Button>
            </div>
          ) : (
            <p role="status">{msg('invitations.auth.checking', 'Checking sign-in status…')}</p>
          )}
        </section>
      </main>
    </div>
  );
}

function AuthenticatedInvitationsPage() {
  const { msg } = useI18n();
  const { account, logout } = useAuth();
  const organizations = useOrganizations();
  const location = useLocation();
  const navigate = useNavigate();
  const invitations = useQuery({ queryKey: ['invitations', account?.uuid], queryFn: listInvitations, retry: false });
  const returnTo = invitationReturnTo(returnToFromSearch(location.searchStr));
  const onResolved = useCallback(
    async (action: 'accept' | 'decline' | null, remaining: number, invitation?: Invitation) => {
      if (action === 'accept' && invitation) {
        const targetName = invitation.organization_name || invitation.organization_uuid;
        let didSwitch = false;
        if (organizations && invitation.organization_uuid) {
          try {
            didSwitch = await organizations.switchOrganization(invitation.organization_uuid);
          } catch {
            didSwitch = false;
          }
          if (!didSwitch) {
            throw new InvitationSwitchError(
              msg(
                'invitations.switchFailed',
                'Joined {organization}, but could not switch to the new organization. Retry switching.',
                { organization: targetName },
              ),
            );
          }
        }
        await navigate({ href: '/', replace: true });
        toast.success(
          didSwitch
            ? msg('invitations.acceptedAndSwitched', 'Joined and switched to {organization}.', {
                organization: targetName,
              })
            : msg('invitations.acceptedToast', 'Joined {organization}.', { organization: targetName }),
        );
        return;
      }
      if (remaining === 0) await navigate({ href: '/', replace: true });
    },
    [msg, navigate, organizations],
  );
  return (
    <>
      <h1 className="text-2xl font-medium leading-8">
        {msg('invitations.page.title', 'Accept organization invitations')}
      </h1>
      <InvitationList
        invitations={invitations.data?.data}
        error={invitations.error}
        loading={invitations.isLoading}
        retry={() => void invitations.refetch()}
        onResolved={onResolved}
        refreshAccountOnAccept={!organizations}
        standalone
      />
      <div className="flex flex-col items-center gap-2">
        <Button variant="ghost" onClick={() => void navigate({ href: returnTo, replace: true })}>
          {invitations.data?.data.length
            ? msg('invitations.page.later', 'Return to console')
            : msg('invitations.backToConsole', 'Return to console')}
        </Button>
        <Button variant="link" onClick={() => void logout()}>
          {msg('account.logout', 'Log out')}
        </Button>
      </div>
    </>
  );
}
