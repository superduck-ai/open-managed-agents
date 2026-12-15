import { useI18n } from '../../shared/i18n';
import { BrandLogo } from '@/shared/brand/BrandLogo';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { useEffect, useRef } from 'react';
import { useAuth } from '../../shared/auth/context';
import { normalizeReturnTo } from '../../shared/auth/redirects';
import { useOrganizations } from '../../shared/organizations/context';
import { useWorkspace } from '../../shared/workspaces/context';
import { ConsoleShell } from './ConsoleLayout';
import { Button } from '../../shared/ui/button';
import { Skeleton } from '../../shared/ui/skeleton';

export function ProtectedConsoleLayout() {
  const { msg } = useI18n();
  const { status, account, logout, refresh } = useAuth();
  const organizations = useOrganizations();
  const { activeWorkspaceId } = useWorkspace();
  const location = useLocation();
  const navigate = useNavigate();
  const redirecting = useRef(false);
  const previousOrgRef = useRef<string | undefined>(organizations?.orgUuid);
  useEffect(() => {
    if (status !== 'anonymous' || redirecting.current || location.pathname === '/login') return;
    redirecting.current = true;
    void navigate({ to: '/login', search: { returnTo: normalizeReturnTo(location.href) }, replace: true });
  }, [location.href, location.pathname, navigate, status]);
  useEffect(() => {
    const nextOrgUuid = organizations?.orgUuid;
    const prevOrgUuid = previousOrgRef.current;
    if (prevOrgUuid && nextOrgUuid && prevOrgUuid !== nextOrgUuid && location.pathname === '/settings/members') {
      const params = new URLSearchParams(location.searchStr);
      if (params.has('workspace')) {
        params.delete('workspace');
        const query = params.toString();
        const normalizedHash = location.hash
          ? location.hash.startsWith('#')
            ? location.hash
            : `#${location.hash}`
          : '';
        void navigate({
          href: `${location.pathname}${query ? `?${query}` : ''}${normalizedHash}`,
          replace: true,
        });
      }
    }
    if (nextOrgUuid) {
      previousOrgRef.current = nextOrgUuid;
    }
  }, [location.hash, location.pathname, location.searchStr, navigate, organizations?.orgUuid]);

  if (status === 'loading') {
    return (
      <div className="grid min-h-screen place-items-center bg-background text-foreground">
        <div role="status" className="flex flex-col items-center gap-5">
          <BrandLogo className="h-10 w-[119px]" />
          <div className="text-sm text-muted-foreground">Loading Open Managed Agents...</div>
        </div>
      </div>
    );
  }

  if (status === 'anonymous') {
    return null;
  }
  if (status === 'error')
    return (
      <div role="alert" className="p-8">
        登录信息加载失败。<Button onClick={() => void refresh().catch(() => undefined)}>重试</Button>
      </div>
    );

  if (organizations && (organizations.error || !organizations.orgUuid || !activeWorkspaceId)) {
    return (
      <ConsoleShell account={account} onLogout={logout} currentPath={location.pathname}>
        {organizations.switching ? (
          <div role="status" className="space-y-6">
            <span className="sr-only">正在加载组织…</span>
            <div className="space-y-2">
              <Skeleton className="h-8 w-40 rounded-lg" />
              <Skeleton className="h-4 w-24 rounded-md" />
            </div>
            <div className="grid gap-4 sm:grid-cols-3">
              <Skeleton className="h-28 rounded-xl" />
              <Skeleton className="h-28 rounded-xl" />
              <Skeleton className="h-28 rounded-xl" />
            </div>
            <Skeleton className="h-64 rounded-xl" />
          </div>
        ) : (
          <div role={organizations.error ? 'alert' : 'status'} className="space-y-3">
            <p>
              {organizations.error
                ? scopeFailureMessage(organizations.error, msg)
                : '暂无可用工作区。请选择组织或接受邀请。'}
            </p>
            <Button variant="outline" onClick={() => void organizations.retry()}>
              重试
            </Button>
          </div>
        )}
      </ConsoleShell>
    );
  }
  return (
    <>
      <div className="contents" inert={organizations?.switching || undefined}>
        <Outlet key={organizations?.orgUuid ?? ''} />
      </div>
      {organizations?.switching && (
        <div
          role="status"
          className="fixed inset-0 z-40 grid place-items-center bg-background/80 text-sm text-muted-foreground"
        >
          {msg('workspace.switching', 'Switching workspace…')}
        </div>
      )}
    </>
  );
}

function scopeFailureMessage(error: unknown, msg: ReturnType<typeof useI18n>['msg']) {
  const status = error && typeof error === 'object' && 'status' in error ? error.status : undefined;
  if (status === 403) return msg('workspace.linkAccessDenied', 'You do not have access to this workspace.');
  if (status === 404) return msg('workspace.linkUnavailable', 'This workspace does not exist or is archived.');
  return msg('workspace.scopeLoadFailed', 'Could not load the organization. Please try again.');
}
