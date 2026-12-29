import { useEffect, useRef, useState } from 'react';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { useQuery } from '@tanstack/react-query';
import { useAuth } from '../../shared/auth/context';
import { useOrganizations } from '../../shared/organizations/context';
import { readPreference } from '../../shared/organizations/scope';
import { hasScopeUnsavedChanges } from '../../shared/organizations/unsaved';
import { returnToFromSearch } from '../../shared/auth/redirects';
import { invitationReturnTo, listInvitations } from './api';

export function InvitationEntryGate() {
  const { status, account } = useAuth();
  const location = useLocation();
  const organizations = useOrganizations();
  const inPlatformAdmin = location.pathname === '/platform-admin' || location.pathname.startsWith('/platform-admin/');
  const wasInPlatformAdmin = useRef(inPlatformAdmin);

  useEffect(() => {
    const returning = wasInPlatformAdmin.current && !inPlatformAdmin;
    wasInPlatformAdmin.current = inPlatformAdmin;
    if (returning && status === 'authenticated' && account && !organizations?.platformScope)
      void organizations?.switchOrganization(readPreference(account.uuid));
  }, [account, inPlatformAdmin, organizations, status]);

  return (
    <>
      {!inPlatformAdmin && status === 'authenticated' && account ? (
        <AuthenticatedInvitationEntry key={account.uuid} accountUuid={account.uuid} />
      ) : null}
      <Outlet />
    </>
  );
}

const INTERACTIVE_EDIT_SELECTOR =
  'button, [role="button"], [role="tab"], [role="menuitem"], [role="option"], [role="switch"], [role="checkbox"], [role="radio"], [contenteditable="true"]';

function isInteractiveEditTarget(target: EventTarget | null): boolean {
  if (!(target instanceof Element)) return false;
  return Boolean(target.closest(INTERACTIVE_EDIT_SELECTOR));
}

function AuthenticatedInvitationEntry({ accountUuid }: { accountUuid: string }) {
  const location = useLocation();
  const navigate = useNavigate();
  const [checked, setChecked] = useState(location.pathname === '/invites');
  const redirecting = useRef(false);
  const initialHref = useRef(location.href);
  const pendingLoginReturnHref = useRef<string | null>(
    location.pathname === '/login' ? returnToFromSearch(location.searchStr) : null,
  );
  const userMovedOrEdited = useRef(false);

  useEffect(() => {
    if (checked) return;
    if (location.href === initialHref.current) return;
    if (pendingLoginReturnHref.current !== null && location.href === pendingLoginReturnHref.current) {
      initialHref.current = location.href;
      pendingLoginReturnHref.current = null;
      return;
    }
    pendingLoginReturnHref.current = null;
    userMovedOrEdited.current = true;
  }, [checked, location.href]);

  useEffect(() => {
    if (checked || typeof document === 'undefined') return;
    const markEdited = () => {
      userMovedOrEdited.current = true;
    };
    const markInteractiveClick = (event: Event) => {
      if (isInteractiveEditTarget(event.target)) {
        userMovedOrEdited.current = true;
      }
    };
    document.addEventListener('input', markEdited, true);
    document.addEventListener('change', markEdited, true);
    document.addEventListener('click', markInteractiveClick, true);
    return () => {
      document.removeEventListener('input', markEdited, true);
      document.removeEventListener('change', markEdited, true);
      document.removeEventListener('click', markInteractiveClick, true);
    };
  }, [checked]);

  const invitations = useQuery({
    queryKey: ['invitations', accountUuid],
    queryFn: listInvitations,
    enabled: !checked,
    retry: false,
    refetchOnMount: 'always',
  });
  useEffect(() => {
    if (checked || redirecting.current || !invitations.isFetchedAfterMount || invitations.isFetching) return;
    if (invitations.isError) {
      setChecked(true);
      return;
    }
    if (!invitations.data?.data.length) {
      setChecked(true);
      return;
    }
    const matchesInitialOrLoginReturn =
      location.href === initialHref.current ||
      (pendingLoginReturnHref.current !== null && location.href === pendingLoginReturnHref.current);
    if (userMovedOrEdited.current || !matchesInitialOrLoginReturn || hasScopeUnsavedChanges()) {
      setChecked(true);
      return;
    }
    redirecting.current = true;
    const target = location.pathname === '/login' ? returnToFromSearch(location.searchStr) : location.href;
    void navigate({ to: '/invites', search: { returnTo: invitationReturnTo(target) }, replace: true })
      .then(() => setChecked(true))
      .catch(() => {
        redirecting.current = false;
        setChecked(true);
      });
  }, [
    checked,
    invitations.isFetchedAfterMount,
    invitations.isFetching,
    invitations.isError,
    invitations.data,
    location,
    navigate,
  ]);

  return null;
}
