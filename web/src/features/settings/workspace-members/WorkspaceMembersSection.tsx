import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import type { ApiError } from '../../../shared/api/client';
import { useI18n } from '../../../shared/i18n';
import type { Workspace } from '../../../shared/workspaces/api';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { toast } from '../../../shared/ui/sonner';
import { MemberDirectoryFilters, type MemberWorkspaceFilterProps } from '../MemberDirectoryFilters';
import { MemberRemovalDialog } from '../MemberRemovalDialog';
import { MembersAccessDenied } from '../MembersAccessDenied';
import { changeWorkspaceMember, listWorkspaceMembers, type WorkspaceMember } from './api';
import { workspaceFilterId } from './memberWorkspaceFilter';
import { WorkspaceMemberTable, type MemberSort } from './WorkspaceMemberTable';

const workspaceRoleFilterOptions = [
  { value: 'admin', label: 'Admin' },
  { value: 'member', label: 'Member' },
] as const;

export function WorkspaceMembersSection({
  orgUuid,
  workspace,
  canManage,
  csrfToken,
  workspaceFilter,
  search,
  onSearch,
  roleFilter,
  onRoleFilter,
  onCountChange,
}: {
  orgUuid: string;
  workspace: Workspace;
  canManage: boolean;
  csrfToken?: string;
  workspaceFilter: MemberWorkspaceFilterProps;
  search: string;
  onSearch: (value: string) => void;
  roleFilter: string;
  onRoleFilter: (value: string) => void;
  onCountChange?: (count: number | null) => void;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const workspaceId = workspaceFilterId(workspace);
  const [sort, setSort] = useState<MemberSort>({ field: 'name', descending: false });
  const [removing, setRemoving] = useState<WorkspaceMember | null>(null);

  const directoryKey = ['console', 'workspace-members', orgUuid, workspaceId] as const;
  const directory = useQuery({
    queryKey: directoryKey,
    queryFn: () => listWorkspaceMembers(orgUuid, workspaceId),
    enabled: Boolean(orgUuid && workspaceId),
    retry: false,
  });

  useEffect(() => {
    onCountChange?.(directory.isSuccess ? directory.data.members.length : null);
  }, [directory.data?.members.length, directory.isSuccess, onCountChange]);

  const removal = useMutation({
    mutationFn: (member: WorkspaceMember) =>
      changeWorkspaceMember(orgUuid, workspaceId, 'delete', member.user_id, member.workspace_role, csrfToken),
    onSuccess: async () => {
      setRemoving(null);
      await queryClient.invalidateQueries({ queryKey: directoryKey });
      await queryClient.invalidateQueries({
        queryKey: ['console', 'workspace-member-candidates', orgUuid, workspaceId],
      });
      toast.success(msg('members.removedFromWorkspaceToast', 'Member removed from workspace.'));
    },
  });

  if ((directory.error as ApiError | null)?.status === 403) {
    return (
      <MembersAccessDenied
        description={msg(
          'members.workspaceAccessDeniedDescription',
          'Workspace members can view this directory. Only workspace or organization administrators can manage workspace members. Contact your administrator.',
        )}
      />
    );
  }

  const members = filterAndSortWorkspaceMembers(directory.data?.members ?? [], search, roleFilter, sort);
  const canManageWorkspace = canManage && Boolean(directory.data?.can_manage_members);

  return (
    <>
      <MemberDirectoryFilters
        workspaceFilter={workspaceFilter}
        search={search}
        onSearch={onSearch}
        role={roleFilter}
        onRole={onRoleFilter}
        roles={workspaceRoleFilterOptions}
        roleLabelPrefix="members.role"
      />
      {directory.isError ? (
        <Alert variant="destructive" className="mb-4">
          <AlertDescription>{directory.error.message}</AlertDescription>
        </Alert>
      ) : null}
      {removal.isError && !removing ? (
        <Alert variant="destructive" className="mb-4">
          <AlertDescription>{removal.error.message}</AlertDescription>
        </Alert>
      ) : null}
      {!directory.isError ? (
        <WorkspaceMemberTable
          members={members}
          loading={directory.isPending}
          pending={removal.isPending}
          canManage={canManageWorkspace}
          sort={sort}
          setSort={setSort}
          onRemove={(member) => {
            removal.reset();
            setRemoving(member);
          }}
        />
      ) : null}
      <MemberRemovalDialog
        open={Boolean(removing)}
        title={msg('members.removeWorkspaceDialogTitle', 'Remove from workspace?')}
        pending={removal.isPending}
        error={removal.error?.message}
        onClose={() => setRemoving(null)}
        onConfirm={() => {
          if (removing) removal.mutate(removing);
        }}
      >
        {msg(
          'members.removeWorkspaceDialogBody',
          'Are you sure you want to remove {email} from workspace {workspace}? They will remain in the organization and keep access to the default workspace.',
          {
            email: removing?.email ?? '',
            workspace: workspace.name,
          },
        )}
      </MemberRemovalDialog>
    </>
  );
}

function filterAndSortWorkspaceMembers(
  members: WorkspaceMember[],
  search: string,
  roleFilter: string,
  sort: MemberSort,
) {
  const keyword = search.trim().toLowerCase();
  return members
    .filter((member) => {
      const matchesKeyword = !keyword || `${member.name} ${member.email}`.toLowerCase().includes(keyword);
      const memberCategory = member.organization_role === 'admin' ? 'admin' : 'member';
      return matchesKeyword && (roleFilter === 'all' || memberCategory === roleFilter);
    })
    .sort((left, right) => {
      const leftValue = sort.field === 'role' ? left.organization_role : left[sort.field];
      const rightValue = sort.field === 'role' ? right.organization_role : right[sort.field];
      return leftValue.localeCompare(rightValue) * (sort.descending ? -1 : 1);
    });
}
