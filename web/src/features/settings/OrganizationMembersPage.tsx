import { RoleSelect } from '../../shared/permissions/RoleSelect';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Info, MoreVertical, Plus, Send, Trash2, UserPlus } from 'lucide-react';
import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type RefObject } from 'react';
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '../../shared/ui/alert-dialog';
import { Alert, AlertDescription, AlertTitle } from '../../shared/ui/alert';
import { Badge } from '../../shared/ui/badge';
import { Button } from '../../shared/ui/button';
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '../../shared/ui/dialog';
import { ResourcePageHeader } from '../../shared/ui/resource-page-header';
import type { ApiError } from '../../shared/api/client';
import { useI18n } from '../../shared/i18n';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '../../shared/ui/dropdown-menu';
import { Label } from '../../shared/ui/label';
import { Skeleton } from '../../shared/ui/skeleton';
import { Textarea } from '../../shared/ui/textarea';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '../../shared/ui/tooltip';
import { toast } from '../../shared/ui/sonner';
import { useAuth } from '../../shared/auth/context';
import { useWorkspace } from '../../shared/workspaces/context';
import { localizedWorkspaceName } from '../../shared/workspaces/display-name';
import { notifyInvitationDelivery } from './invitationDelivery';
import { MembersAccessDenied } from './MembersAccessDenied';
import { canManageMembers, canViewMembers } from '../../shared/permissions/members';
import { roleOptions, type PlatformRole } from '../../shared/permissions/roles';
import { OrganizationMemberList } from './OrganizationMemberList';
import { OrganizationMemberRemoval } from './OrganizationMemberRemoval';
import { AddWorkspaceMemberDialog } from './workspace-members/AddWorkspaceMemberDialog';
import { changeWorkspaceMember } from './workspace-members/api';
import {
  nonDefaultActiveWorkspaces,
  readWorkspaceFilterFromLocation,
  readWorkspaceFilterFromSearch,
  resolveWorkspaceFilter,
  syncWorkspaceFilterInLocation,
  workspaceFilterId,
} from './workspace-members/memberWorkspaceFilter';
import { WorkspaceMembersSection } from './workspace-members/WorkspaceMembersSection';
import {
  createOrganizationInvite,
  deleteOrganizationInvite,
  listOrganizationInvites,
  listOrganizationMembers,
  resendOrganizationInvite,
  updateOrganizationMemberRole,
  type OrganizationInvite,
  type OrganizationMember,
} from './membersApi';

type OrganizationMemberRow = OrganizationMember | OrganizationInvite;
type InviteValidationError = { type: 'invalid-email'; emails: string[] } | { type: 'too-many' };

export function OrganizationMembersPage({
  routeSearch,
  onWorkspaceFilterChange,
}: {
  routeSearch?: string;
  onWorkspaceFilterChange?: (workspaceId: string) => void;
} = {}) {
  const { msg } = useI18n();
  const { account } = useAuth();
  const { orgUuid } = useWorkspace();
  const bootstrapOrganization = account?.memberships?.find((membership) => membership.organization?.uuid)?.organization;
  const activeOrgUuid = orgUuid ?? bootstrapOrganization?.uuid;

  if (!activeOrgUuid) {
    return (
      <section>
        <ResourcePageHeader contentGap="content" title={msg('members.title', 'Members')} />
        <p className="text-sm leading-5 text-muted-foreground">
          {msg('members.noOrganization', 'No organization is available for this session.')}
        </p>
      </section>
    );
  }

  if (!canViewMembers(account, activeOrgUuid)) {
    return <OrganizationMembersAccessDenied />;
  }

  return (
    <OrganizationMembersAdminPage
      key={`${activeOrgUuid}:${canManageMembers(account, activeOrgUuid)}`}
      activeOrgUuid={activeOrgUuid}
      routeSearch={routeSearch}
      onWorkspaceFilterChange={onWorkspaceFilterChange}
    />
  );
}

function pendingInvitesQueryKey(orgUuid: string) {
  return ['console', 'organization-invites', orgUuid, 'pending'] as const;
}

function OrganizationMembersAdminPage({
  activeOrgUuid,
  routeSearch,
  onWorkspaceFilterChange,
}: {
  activeOrgUuid: string;
  routeSearch?: string;
  onWorkspaceFilterChange?: (workspaceId: string) => void;
}) {
  const { msg } = useI18n();
  const { account, csrfToken, organizationAccess } = useAuth();
  const canManage = canManageMembers(account, activeOrgUuid);
  const { activeWorkspace, workspaces, isLoading: workspacesLoading } = useWorkspace();
  const queryClient = useQueryClient();
  const activeOrganization = resolveActiveOrganization(account, organizationAccess, activeOrgUuid);
  const nonDefaultWorkspaces = useMemo(() => nonDefaultActiveWorkspaces(workspaces), [workspaces]);
  const manageableWorkspaces = useMemo(
    () =>
      canManage
        ? nonDefaultWorkspaces
        : nonDefaultWorkspaces.filter((workspace) => workspace.effective_role === 'workspace_admin'),
    [canManage, nonDefaultWorkspaces],
  );
  const [requestedWorkspaceId, setRequestedWorkspaceId] = useState(() =>
    routeSearch !== undefined ? readWorkspaceFilterFromSearch(routeSearch) : readWorkspaceFilterFromLocation(),
  );
  const requestedWorkspaceRef = useRef(requestedWorkspaceId);
  const [workspaceMemberCount, setWorkspaceMemberCount] = useState<number | null>(null);
  const [memberSearch, setMemberSearch] = useState('');
  const [roleFilter, setRoleFilter] = useState('all');
  const [inviteOpen, setInviteOpen] = useState(false);
  const [addToWorkspaceOpen, setAddToWorkspaceOpen] = useState(false);
  const addToWorkspaceTriggerRef = useRef<HTMLButtonElement>(null);
  const invitesQueryKey = pendingInvitesQueryKey(activeOrgUuid);

  const selectWorkspaceFilter = useCallback(
    (nextWorkspaceId: string) => {
      const normalized = nextWorkspaceId === 'all' ? '' : nextWorkspaceId;
      requestedWorkspaceRef.current = normalized;
      setRequestedWorkspaceId(normalized);
      setMemberSearch('');
      setRoleFilter('all');
      setWorkspaceMemberCount(null);
      if (onWorkspaceFilterChange) {
        onWorkspaceFilterChange(normalized);
      } else {
        syncWorkspaceFilterInLocation(normalized);
      }
    },
    [onWorkspaceFilterChange],
  );

  useEffect(() => {
    if (routeSearch === undefined) {
      return;
    }
    const nextFromRoute = readWorkspaceFilterFromSearch(routeSearch);
    if (nextFromRoute === requestedWorkspaceRef.current) {
      return;
    }
    requestedWorkspaceRef.current = nextFromRoute;
    setRequestedWorkspaceId(nextFromRoute);
    setMemberSearch('');
    setRoleFilter('all');
    setWorkspaceMemberCount(null);
  }, [routeSearch]);

  useEffect(() => {
    if (routeSearch !== undefined) {
      return;
    }
    const handlePopState = () => {
      const nextFromLocation = readWorkspaceFilterFromLocation();
      requestedWorkspaceRef.current = nextFromLocation;
      setRequestedWorkspaceId(nextFromLocation);
      setMemberSearch('');
      setRoleFilter('all');
      setWorkspaceMemberCount(null);
    };
    window.addEventListener('popstate', handlePopState);
    return () => window.removeEventListener('popstate', handlePopState);
  }, [routeSearch]);

  const filterState = useMemo(
    () => resolveWorkspaceFilter(requestedWorkspaceId, workspaces, workspacesLoading),
    [requestedWorkspaceId, workspaces, workspacesLoading],
  );
  const isWorkspaceView = filterState.kind === 'workspace';
  const showOrganizationTable = filterState.kind === 'all' || filterState.kind === 'default_notice';
  const directory = useOrganizationDirectory({
    activeOrgUuid,
    enabled: showOrganizationTable,
    csrfToken,
    memberSearch,
    roleFilter,
  });

  const addWorkspaceMemberMutation = useMutation({
    mutationFn: ({ workspaceId, userId }: { workspaceId: string; userId: string }) =>
      changeWorkspaceMember(activeOrgUuid, workspaceId, 'create', userId, 'workspace_user', csrfToken),
    onSuccess: async (_result, { workspaceId }) => {
      setAddToWorkspaceOpen(false);
      await queryClient.invalidateQueries({ queryKey: ['console', 'workspace-members', activeOrgUuid, workspaceId] });
      await queryClient.invalidateQueries({
        queryKey: ['console', 'workspace-member-candidates', activeOrgUuid, workspaceId],
      });
      toast.success(msg('members.addedToWorkspaceToast', 'Member added to workspace.'));
    },
  });

  if (showOrganizationTable && directory.permissionDenied) {
    return <OrganizationMembersAccessDenied />;
  }

  const workspaceFilter = {
    value: isWorkspaceView ? workspaceFilterId(filterState.workspace) : 'all',
    workspaces: nonDefaultWorkspaces,
    onChange: selectWorkspaceFilter,
  };
  const headerCount = isWorkspaceView ? workspaceMemberCount : directory.badgeCount;
  const headerDescription = isWorkspaceView
    ? msg(
        'members.workspaceNotice',
        'Organization admins automatically have access to every workspace. Other organization members must be added to this workspace.',
      )
    : memberScopeLabel(activeOrganization, activeWorkspace.name, msg);
  const organizationName = activeOrganization?.name ?? msg('members.fallbackOrgName', 'this organization');

  return (
    <section data-testid="organization-members-page">
      <ResourcePageHeader
        contentGap="content"
        title={msg('members.title', 'Members')}
        description={headerDescription}
        titleAdornment={
          headerCount !== null ? (
            <Badge variant="secondary" className="min-w-5 rounded-full px-1.5">
              {headerCount}
            </Badge>
          ) : null
        }
        actions={
          canManage || manageableWorkspaces.length > 0 ? (
            <MembersPageActions
              addToWorkspaceTriggerRef={addToWorkspaceTriggerRef}
              canInvite={canManage}
              hasManageableWorkspaces={manageableWorkspaces.length > 0}
              onAddToWorkspace={() => {
                addWorkspaceMemberMutation.reset();
                setAddToWorkspaceOpen(true);
              }}
              onInvite={() => {
                directory.clearInviteError();
                setInviteOpen(true);
              }}
            />
          ) : null
        }
      />

      <WorkspaceFilterNotice kind={filterState.kind} onClear={() => selectWorkspaceFilter('all')} />

      {filterState.kind === 'loading' ? (
        <div className="space-y-3" aria-label={msg('workspace.loading', 'Loading workspaces...')}>
          <Skeleton className="h-9 w-full max-w-md" />
          <Skeleton className="h-12 w-full" />
          <Skeleton className="h-12 w-full" />
        </div>
      ) : null}

      {isWorkspaceView ? (
        <WorkspaceMembersSection
          key={workspaceFilterId(filterState.workspace)}
          orgUuid={activeOrgUuid}
          workspace={filterState.workspace}
          csrfToken={csrfToken}
          workspaceFilter={workspaceFilter}
          search={memberSearch}
          onSearch={setMemberSearch}
          roleFilter={roleFilter}
          onRoleFilter={setRoleFilter}
          onCountChange={setWorkspaceMemberCount}
        />
      ) : null}

      {showOrganizationTable ? (
        <>
          {directory.roleError ? <InlineNotice>{directory.roleError}</InlineNotice> : null}
          {directory.inviteActionError ? <InlineNotice>{directory.inviteActionError}</InlineNotice> : null}
          <OrganizationMemberList
            workspaceFilter={workspaceFilter}
            rows={directory.filteredRows}
            canManage={canManage}
            canEdit={(member) => !isCurrentAccountMember(account, member)}
            onRole={directory.updateRole}
            pendingRoleMemberId={directory.pendingRoleMemberId}
            rolePending={directory.rolePending}
            renderActions={(row) =>
              renderOrganizationRowAction({
                row,
                canManage,
                account,
                activeOrgUuid,
                organizationName,
                csrfToken,
                directory,
              })
            }
            loading={directory.isInitialLoading}
            hasError={directory.hasTableError}
            filtered={Boolean(memberSearch.trim()) || roleFilter !== 'all'}
            onRetry={directory.retry}
            search={memberSearch}
            onSearch={setMemberSearch}
            role={roleFilter}
            onFilterRole={setRoleFilter}
          />
        </>
      ) : null}

      {addToWorkspaceOpen ? (
        <AddWorkspaceMemberDialog
          orgUuid={activeOrgUuid}
          workspaces={manageableWorkspaces}
          initialWorkspaceId={isWorkspaceView ? workspaceFilterId(filterState.workspace) : undefined}
          returnFocus={addToWorkspaceTriggerRef}
          open
          onClose={() => setAddToWorkspaceOpen(false)}
          pending={addWorkspaceMemberMutation.isPending}
          error={addWorkspaceMemberMutation.error ? errorMessage(addWorkspaceMemberMutation.error) : undefined}
          onAdd={(workspaceId, userId) => addWorkspaceMemberMutation.mutate({ workspaceId, userId })}
        />
      ) : null}

      <InviteMembersDialog
        open={inviteOpen}
        activeOrgUuid={activeOrgUuid}
        csrfToken={csrfToken}
        onOpenChange={setInviteOpen}
        onInvited={(createdInvites) => {
          queryClient.setQueryData<OrganizationInvite[]>(invitesQueryKey, (current) => [
            ...createdInvites,
            ...(current ?? []),
          ]);
          notifyInvitationDelivery(createdInvites, msg);
        }}
      />
      <InviteRevokeDialog
        invite={directory.inviteToRevoke}
        isSubmitting={directory.deleteInvitePending}
        onCancel={directory.cancelRevoke}
        onConfirm={directory.confirmRevoke}
      />
    </section>
  );
}

function useOrganizationDirectory({
  activeOrgUuid,
  enabled,
  csrfToken,
  memberSearch,
  roleFilter,
}: {
  activeOrgUuid: string;
  enabled: boolean;
  csrfToken?: string;
  memberSearch: string;
  roleFilter: string;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const [inviteActionError, setInviteActionError] = useState<string | null>(null);
  const [inviteToRevoke, setInviteToRevoke] = useState<OrganizationInvite | null>(null);
  const [pendingRoleMemberId, setPendingRoleMemberId] = useState<string | null>(null);
  const membersQueryKey = ['console', 'organization-members', activeOrgUuid] as const;
  const invitesQueryKey = pendingInvitesQueryKey(activeOrgUuid);

  const membersQuery = useQuery({
    queryKey: membersQueryKey,
    queryFn: () => listOrganizationMembers(activeOrgUuid),
    enabled: Boolean(activeOrgUuid) && enabled,
    retry: false,
  });

  const invitesQuery = useQuery({
    queryKey: invitesQueryKey,
    queryFn: () => listOrganizationInvites(activeOrgUuid, 'pending'),
    enabled: Boolean(activeOrgUuid) && enabled,
    retry: false,
  });

  const updateRoleMutation = useMutation({
    mutationFn: ({ member, role }: { member: OrganizationMember; role: PlatformRole }) =>
      updateOrganizationMemberRole(activeOrgUuid, member.id, role, csrfToken),
    onMutate: ({ member }) => setPendingRoleMemberId(member.id),
    onSuccess: (updatedMember) => {
      queryClient.setQueryData<OrganizationMember[]>(
        membersQueryKey,
        (current) =>
          current?.map((member) => (member.id === updatedMember.id ? updatedMember : member)) ?? [updatedMember],
      );
      void queryClient.invalidateQueries({ queryKey: ['console', 'workspace-members', activeOrgUuid] });
      void queryClient.invalidateQueries({ queryKey: ['console', 'workspace-member-candidates', activeOrgUuid] });
    },
    onSettled: () => setPendingRoleMemberId(null),
  });

  const resendInviteMutation = useMutation({
    mutationFn: (invite: OrganizationInvite) => resendOrganizationInvite(activeOrgUuid, invite.id, csrfToken),
    onSuccess: (updatedInvite) => {
      queryClient.setQueryData<OrganizationInvite[]>(
        invitesQueryKey,
        (current) =>
          current?.map((invite) => (invite.id === updatedInvite.id ? updatedInvite : invite)) ?? [updatedInvite],
      );
      setInviteActionError(null);
      notifyInvitationDelivery([updatedInvite], msg);
    },
    onError: (error) => setInviteActionError(errorMessage(error)),
  });

  const deleteInviteMutation = useMutation({
    mutationFn: (invite: OrganizationInvite) => deleteOrganizationInvite(activeOrgUuid, invite.id, csrfToken),
    onSuccess: (_deletedInvite, invite) => {
      queryClient.setQueryData<OrganizationInvite[]>(
        invitesQueryKey,
        (current) => current?.filter((existingInvite) => existingInvite.id !== invite.id) ?? [],
      );
      setInviteToRevoke(null);
      setInviteActionError(null);
      toast.success(msg('members.revoked', 'Invitation revoked.'));
    },
    onError: (error) => setInviteActionError(errorMessage(error)),
  });

  const tableRows = useMemo<OrganizationMemberRow[]>(
    () => [...(invitesQuery.data ?? []), ...(membersQuery.data ?? [])],
    [invitesQuery.data, membersQuery.data],
  );
  const filteredRows = useMemo(
    () => filterOrganizationRows(tableRows, memberSearch, roleFilter),
    [tableRows, roleFilter, memberSearch],
  );
  const inviteError = invitesQuery.error;
  const isInitialLoading = membersQuery.isPending || invitesQuery.isPending;
  const hasTableError = membersQuery.isError || Boolean(inviteError);

  return {
    filteredRows,
    badgeCount: enabled && !isInitialLoading && !hasTableError ? tableRows.length : null,
    isInitialLoading,
    hasTableError,
    permissionDenied: [membersQuery.error, inviteError].some(isPermissionDenied),
    roleError: updateRoleMutation.isError ? errorMessage(updateRoleMutation.error) : null,
    inviteActionError,
    clearInviteError: () => setInviteActionError(null),
    pendingRoleMemberId,
    rolePending: updateRoleMutation.isPending,
    invitePending: resendInviteMutation.isPending || deleteInviteMutation.isPending,
    deleteInvitePending: deleteInviteMutation.isPending,
    inviteToRevoke,
    updateRole: (member: OrganizationMember, role: PlatformRole) => updateRoleMutation.mutate({ member, role }),
    resendInvite: (invite: OrganizationInvite) => {
      setInviteActionError(null);
      resendInviteMutation.mutate(invite);
    },
    requestRevoke: (invite: OrganizationInvite) => {
      setInviteActionError(null);
      setInviteToRevoke(invite);
    },
    cancelRevoke: () => {
      if (!deleteInviteMutation.isPending) setInviteToRevoke(null);
    },
    confirmRevoke: () => {
      if (inviteToRevoke) deleteInviteMutation.mutate(inviteToRevoke);
    },
    retry: () => {
      membersQuery.refetch();
      invitesQuery.refetch();
    },
  };
}

function renderOrganizationRowAction({
  row,
  canManage,
  account,
  activeOrgUuid,
  organizationName,
  csrfToken,
  directory,
}: {
  row: OrganizationMemberRow;
  canManage: boolean;
  account: ReturnType<typeof useAuth>['account'];
  activeOrgUuid: string;
  organizationName: string;
  csrfToken?: string;
  directory: ReturnType<typeof useOrganizationDirectory>;
}) {
  if (!canManage) return null;
  if (isInviteRow(row)) {
    return (
      <InviteActionsMenu
        invite={row}
        disabled={directory.invitePending}
        onResend={directory.resendInvite}
        onRevoke={directory.requestRevoke}
      />
    );
  }
  if (isCurrentAccountMember(account, row)) return <span aria-hidden className="block h-8 w-8" />;
  return (
    <OrganizationMemberRemoval
      orgUuid={activeOrgUuid}
      organizationName={organizationName}
      member={row}
      csrfToken={csrfToken}
      disabled={directory.rolePending}
    />
  );
}

function resolveActiveOrganization(
  account: ReturnType<typeof useAuth>['account'],
  organizationAccess: ReturnType<typeof useAuth>['organizationAccess'],
  activeOrgUuid: string,
) {
  if (organizationAccess?.organization.uuid === activeOrgUuid) return organizationAccess.organization;
  return (
    account?.memberships?.find((membership) => membership.organization?.uuid === activeOrgUuid)?.organization ??
    account?.memberships?.find((membership) => membership.organization?.uuid)?.organization
  );
}

function WorkspaceFilterNotice({
  kind,
  onClear,
}: {
  kind: 'all' | 'loading' | 'workspace' | 'default_notice' | 'unavailable';
  onClear: () => void;
}) {
  const { msg } = useI18n();
  if (kind !== 'default_notice' && kind !== 'unavailable') return null;
  const isDefault = kind === 'default_notice';
  const Icon = isDefault ? Info : AlertCircle;
  return (
    <Alert className="mb-4">
      <Icon className="size-4" aria-hidden />
      <AlertDescription className="flex flex-wrap items-center justify-between gap-2">
        <span>
          {isDefault
            ? msg('members.defaultNotice', 'Members for the default workspace are managed at the organization level.')
            : msg(
                'members.workspaceUnavailable',
                'This workspace is unavailable or you do not have permission to view its members.',
              )}
        </span>
        <Button type="button" variant="outline" size="sm" onClick={onClear}>
          {isDefault
            ? msg('members.workspaceFilterClear', 'Clear workspace filter')
            : msg('members.backToOrganizationMembers', 'View organization members')}
        </Button>
      </AlertDescription>
    </Alert>
  );
}

function filterOrganizationRows(rows: OrganizationMemberRow[], search: string, roleFilter: string) {
  const keyword = search.trim().toLowerCase();
  return rows.filter((row) => {
    if (roleFilter !== 'all' && normalizePlatformRole(row.role) !== roleFilter) return false;
    return (
      !keyword ||
      (!isInviteRow(row) && row.name?.toLowerCase().includes(keyword)) ||
      row.email.toLowerCase().includes(keyword)
    );
  });
}

function MembersPageActions({
  addToWorkspaceTriggerRef,
  canInvite,
  hasManageableWorkspaces,
  onAddToWorkspace,
  onInvite,
}: {
  addToWorkspaceTriggerRef: RefObject<HTMLButtonElement | null>;
  canInvite: boolean;
  hasManageableWorkspaces: boolean;
  onAddToWorkspace: () => void;
  onInvite: () => void;
}) {
  const { msg } = useI18n();
  const addButton = (
    <Button
      ref={addToWorkspaceTriggerRef}
      type="button"
      variant="outline"
      size="lg"
      disabled={!hasManageableWorkspaces}
      onClick={onAddToWorkspace}
    >
      <UserPlus className="size-4" aria-hidden />
      {msg('members.addToWorkspace', 'Add to Workspace')}
    </Button>
  );

  return (
    <div className="flex flex-wrap items-center gap-2">
      {hasManageableWorkspaces ? (
        addButton
      ) : (
        <TooltipProvider>
          <Tooltip>
            <TooltipTrigger render={<span className="inline-flex">{addButton}</span>} />
            <TooltipContent>
              {msg('members.noNonDefaultWorkspacesHint', 'Create a workspace first to add members.')}
            </TooltipContent>
          </Tooltip>
        </TooltipProvider>
      )}
      {canInvite ? (
        <Button size="lg" onClick={onInvite}>
          <Plus className="size-4" aria-hidden />
          {msg('members.inviteToOrganization', 'Invite to organization')}
        </Button>
      ) : null}
    </div>
  );
}

function OrganizationMembersAccessDenied() {
  const { msg } = useI18n();

  return (
    <section data-testid="organization-members-page">
      <ResourcePageHeader contentGap="content" title={msg('members.title', 'Members')} />
      <MembersAccessDenied
        description={msg(
          'members.accessDeniedDescription',
          'Organization members can view this directory. Only organization administrators can manage organization members. Contact your organization administrator.',
        )}
      />
    </section>
  );
}

function isPermissionDenied(error: unknown) {
  return Boolean(error && typeof error === 'object' && (error as Partial<ApiError>).status === 403);
}

function InviteMembersDialog({
  open,
  activeOrgUuid,
  csrfToken,
  onOpenChange,
  onInvited,
}: {
  open: boolean;
  activeOrgUuid: string;
  csrfToken?: string;
  onOpenChange: (open: boolean) => void;
  onInvited: (createdInvites: OrganizationInvite[]) => void;
}) {
  const { msg } = useI18n();
  const [emailsValue, setEmailsValue] = useState('');
  const [role, setRole] = useState<PlatformRole>('user');
  const [submitValidationError, setSubmitValidationError] = useState<InviteValidationError | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const parsedEmails = parseEmailAddresses(emailsValue);

  const inviteMutation = useMutation({
    mutationFn: async ({ emails, inviteRole }: { emails: string[]; inviteRole: PlatformRole }) => {
      const createdInvites: OrganizationInvite[] = [];
      for (const email of emails) {
        createdInvites.push(await createOrganizationInvite(activeOrgUuid, email, inviteRole, csrfToken));
      }
      return createdInvites;
    },
    onSuccess: (createdInvites) => {
      onOpenChange(false);
      onInvited(createdInvites);
    },
  });

  const canSubmit = parsedEmails.length > 0 && !inviteMutation.isPending;

  const resetInvite = () => {
    setEmailsValue('');
    setRole('user');
    setSubmitValidationError(null);
    inviteMutation.reset();
  };

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!canSubmit) {
      return;
    }
    if (parsedEmails.length > 50) {
      setSubmitValidationError({ type: 'too-many' });
      return;
    }
    const invalidEmails = parsedEmails.filter((email) => !isEmailLike(email));
    if (invalidEmails.length > 0) {
      setSubmitValidationError({ type: 'invalid-email', emails: invalidEmails });
      return;
    }
    setSubmitValidationError(null);
    inviteMutation.mutate({ emails: parsedEmails, inviteRole: role });
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(nextOpen, details) => {
        if (!nextOpen && inviteMutation.isPending) {
          details.cancel();
          return;
        }
        onOpenChange(nextOpen);
      }}
      onOpenChangeComplete={(nextOpen) => {
        if (!nextOpen) resetInvite();
      }}
    >
      <DialogContent
        closeButtonDisabled={inviteMutation.isPending}
        className="grid-rows-[auto_minmax(0,1fr)] max-h-[min(720px,calc(100dvh-2rem))] overflow-clip sm:max-w-[520px]"
        initialFocus={textareaRef}
      >
        <DialogHeader>
          <DialogTitle className="text-xl font-medium leading-7 text-foreground">
            {msg('members.invite', 'Invite')}
          </DialogTitle>
        </DialogHeader>
        <form className="flex min-h-0 flex-col gap-5" onSubmit={handleSubmit}>
          <div className="subtle-scrollbar min-h-0 space-y-5 overflow-y-auto">
            <div>
              <Label htmlFor="invite-emails" className="mb-2">
                {msg('members.emails', 'Email addresses')}
              </Label>
              <Textarea
                ref={textareaRef}
                id="invite-emails"
                value={emailsValue}
                onChange={(event) => {
                  setEmailsValue(event.target.value);
                  inviteMutation.reset();
                }}
                placeholder={'claude.shannon@example.com\nshannon.claude@example.com'}
                className="min-h-[132px] resize-y"
                disabled={inviteMutation.isPending}
                aria-invalid={submitValidationError ? true : undefined}
                aria-describedby="invite-emails-help"
              />
              <p id="invite-emails-help" className="mt-2 text-xs leading-5 text-muted-foreground">
                {msg('members.emails.help', 'Separate addresses with commas, spaces, or new lines. Up to 50 at once.')}
              </p>
            </div>

            <div>
              <Label className="mb-2">{msg('members.role', 'Role')}</Label>
              <RoleSelect
                ariaLabel={msg('members.role', 'Role')}
                value={role}
                disabled={inviteMutation.isPending}
                className="w-full"
                contentClassName="min-w-[300px]"
                onChange={(nextRole) => {
                  setRole(nextRole);
                  inviteMutation.reset();
                }}
              />
              {role === 'user' ? (
                <p className="mt-2 text-xs leading-5 text-muted-foreground">
                  {msg(
                    'members.inviteUserWorkspaceHint',
                    'Users can access the default workspace by default. Add them to other workspaces after they join.',
                  )}
                </p>
              ) : null}
            </div>

            {submitValidationError ? <InviteValidationNotice error={submitValidationError} /> : null}
            {inviteMutation.isError ? <InlineNotice>{errorMessage(inviteMutation.error)}</InlineNotice> : null}
          </div>
          <DialogFooter className="shrink-0 sm:justify-end">
            <Button
              type="button"
              variant="outline"
              onClick={() => onOpenChange(false)}
              disabled={inviteMutation.isPending}
            >
              {msg('common.cancel', 'Cancel')}
            </Button>
            <Button type="submit" size="lg" disabled={!canSubmit}>
              {inviteMutation.isPending ? msg('members.inviting', 'Inviting...') : msg('members.invite', 'Invite')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function InviteActionsMenu({
  invite,
  disabled,
  onResend,
  onRevoke,
}: {
  invite: OrganizationInvite;
  disabled: boolean;
  onResend: (invite: OrganizationInvite) => void;
  onRevoke: (invite: OrganizationInvite) => void;
}) {
  const { msg } = useI18n();
  return (
    <div className="flex justify-end">
      <DropdownMenu>
        <DropdownMenuTrigger
          disabled={disabled}
          render={
            <Button
              variant="ghost"
              size="icon"
              className="text-muted-foreground"
              aria-label={msg('managedAgents.common.moreActions', 'More actions')}
            />
          }
        >
          <MoreVertical className="size-4" aria-hidden />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-44">
          <DropdownMenuItem onClick={() => onResend(invite)}>
            <Send className="size-4" aria-hidden />
            <span>{msg('members.resend', 'Resend invite')}</span>
          </DropdownMenuItem>
          <DropdownMenuItem variant="destructive" onClick={() => onRevoke(invite)}>
            <Trash2 className="size-4" aria-hidden />
            <span>{msg('members.revokeInvitation', 'Revoke invitation')}</span>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}

function InviteRevokeDialog({
  invite,
  isSubmitting,
  onCancel,
  onConfirm,
}: {
  invite: OrganizationInvite | null;
  isSubmitting: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const { msg } = useI18n();
  const [content, setContent] = useState(invite);
  if (invite && invite !== content) setContent(invite);

  return (
    <AlertDialog
      open={Boolean(invite)}
      onOpenChange={(nextOpen, details) => {
        if (!nextOpen && isSubmitting) {
          details.cancel();
          return;
        }
        if (!nextOpen) onCancel();
      }}
    >
      <AlertDialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] max-h-[calc(100dvh-2rem)] overflow-clip">
        <AlertDialogHeader>
          <AlertDialogTitle>{msg('members.revokeTitle', 'Revoke invitation?')}</AlertDialogTitle>
        </AlertDialogHeader>
        <div className="subtle-scrollbar min-h-0 min-w-0 overflow-y-auto">
          <AlertDialogDescription className="[overflow-wrap:anywhere]">
            {msg('members.revokeBody', 'Are you sure you want to revoke the invitation for {email}?', {
              email: content?.email ?? '',
            })}
          </AlertDialogDescription>
        </div>
        <AlertDialogFooter>
          <AlertDialogCancel disabled={isSubmitting}>{msg('common.cancel', 'Cancel')}</AlertDialogCancel>
          <AlertDialogAction variant="destructive" disabled={isSubmitting} onClick={onConfirm}>
            {isSubmitting ? msg('members.revoking', 'Revoking...') : msg('members.revoke', 'Revoke')}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

function InviteValidationNotice({ error }: { error: InviteValidationError }) {
  const { msg } = useI18n();
  if (error.type === 'too-many') {
    return (
      <Alert variant="destructive">
        <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
        <AlertDescription>{msg('members.tooMany', 'Invite up to 50 email addresses at once.')}</AlertDescription>
      </Alert>
    );
  }

  return (
    <Alert variant="destructive">
      <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
      <AlertTitle>
        {error.emails.length === 1
          ? msg('members.invalidEmail', 'Invalid email address:')
          : msg('members.invalidEmails', 'Invalid email addresses:')}
      </AlertTitle>
      <AlertDescription>
        {error.emails.map((email) => (
          <p key={email}>{email}</p>
        ))}
        <p>{msg('members.fixEmails', 'Please remove or fix before sending invitations.')}</p>
      </AlertDescription>
    </Alert>
  );
}

function InlineNotice({ children }: { children: string }) {
  return (
    <Alert variant="destructive" className="mb-4">
      <AlertCircle className="size-4 shrink-0" aria-hidden />
      <AlertDescription>{children}</AlertDescription>
    </Alert>
  );
}

function isInviteRow(row: OrganizationMemberRow): row is OrganizationInvite {
  return row.type === 'invite';
}

function memberScopeLabel(
  organization: { name?: string } | undefined,
  workspaceName: string,
  msg: ReturnType<typeof useI18n>['msg'],
) {
  return organization?.name || localizedWorkspaceName(workspaceName, msg);
}

function normalizePlatformRole(role: unknown): PlatformRole {
  const value = typeof role === 'string' ? role.trim().toLowerCase() : '';
  return roleOptions.some((option) => option.value === value) ? (value as PlatformRole) : 'user';
}

function isCurrentAccountMember(account: ReturnType<typeof useAuth>['account'], member: OrganizationMember) {
  if (!account) {
    return false;
  }
  return (
    account.memberships?.some((membership) => member.id === membership.user_id || member.id === membership.user_uuid) ||
    member.id === account.uuid ||
    member.id === account.tagged_id ||
    (member.email !== '' && member.email.toLowerCase() === account.email_address.toLowerCase())
  );
}

function parseEmailAddresses(value: string) {
  return value
    .split(/[,\s]+/)
    .map((email) => email.trim())
    .filter(Boolean);
}

function isEmailLike(value: string) {
  return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(value);
}

function errorMessage(error: unknown) {
  if (error && typeof error === 'object' && 'message' in error && typeof error.message === 'string') {
    return error.message;
  }
  return 'Something went wrong.';
}
