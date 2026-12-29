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

function AuthenticatedInvitationEntry({ accountUuid }: { accountUuid: string }) {
  const location = useLocation();
  const navigate = useNavigate();
  const [checked, setChecked] = useState(location.pathname === '/invites');
  const redirecting = useRef(false);
  const initialHref = useRef(location.href);
  const userMovedOrEdited = useRef(false);

  useEffect(() => {
    if (checked) return;
    if (location.href !== initialHref.current) {
      userMovedOrEdited.current = true;
    }
  }, [checked, location.href]);

  useEffect(() => {
    if (checked || typeof document === 'undefined') return;
    const markEdited = () => {
      userMovedOrEdited.current = true;
    };
    document.addEventListener('input', markEdited, true);
    document.addEventListener('change', markEdited, true);
    return () => {
      document.removeEventListener('input', markEdited, true);
      document.removeEventListener('change', markEdited, true);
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
    if (userMovedOrEdited.current || location.href !== initialHref.current || hasScopeUnsavedChanges()) {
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
