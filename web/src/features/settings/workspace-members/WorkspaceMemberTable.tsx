import { ArrowUpDown, Trash2 } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { Button } from '../../../shared/ui/button';
import {
  DataTableCell,
  DataTableRow,
  MoreActionsButton,
  dataTableActionsColumnClassName,
  dataTableClassName,
  dataTableHeaderCellClassName,
  dataTableHeaderRowClassName,
  dataTableMetaColumnClassName,
  dataTablePrimaryColumnClassName,
} from '../../../shared/ui/data-table-interactions';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { TableSkeletonRows } from '../../../shared/ui/resource-table';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '../../../shared/ui/table';
import type { WorkspaceMember } from './api';

export type MemberSort = { field: 'name' | 'email' | 'role'; descending: boolean };

export function workspaceMemberDisplayRole(
  member: Pick<WorkspaceMember, 'organization_role'>,
  msg: ReturnType<typeof useI18n>['msg'],
) {
  if (member.organization_role === 'admin') {
    return msg('members.workspaceRoleInheritedAdmin', 'Admin (inherited)');
  }
  return msg('members.workspaceRoleMember', 'Member');
}

export function WorkspaceMemberTable({
  members,
  loading,
  pending,
  canManage,
  sort,
  setSort,
  onRemove,
}: {
  members: WorkspaceMember[];
  loading: boolean;
  pending: boolean;
  canManage: boolean;
  sort: MemberSort;
  setSort: (sort: MemberSort) => void;
  onRemove: (member: WorkspaceMember) => void;
}) {
  const { msg } = useI18n();
  const showRows = !loading && members.length > 0;
  const columnLabels = {
    name: msg('members.table.name', 'Name'),
    email: msg('members.email', 'Email'),
    role: msg('members.role', 'Role'),
  } as const;
  const columnClasses = {
    name: dataTablePrimaryColumnClassName,
    email: dataTableMetaColumnClassName,
    role: cn(dataTableMetaColumnClassName, 'w-[200px]'),
  } as const;

  return (
    <Table className={dataTableClassName} aria-label={msg('members.table.workspaceMembers', 'Workspace members')}>
      {showRows || loading ? (
        <TableHeader>
          <TableRow className={dataTableHeaderRowClassName}>
            {(['name', 'email', 'role'] as const).map((field) => (
              <TableHead
                key={field}
                className={cn(dataTableHeaderCellClassName, columnClasses[field])}
                aria-sort={sort.field === field ? (sort.descending ? 'descending' : 'ascending') : 'none'}
              >
                <Button
                  variant="ghost"
                  size="sm"
                  className="-ml-2 h-7 px-2 text-xs font-medium text-muted-foreground hover:text-foreground"
                  onClick={() => setSort({ field, descending: sort.field === field && !sort.descending })}
                >
                  {columnLabels[field]}
                  <ArrowUpDown className="size-3" aria-hidden />
                </Button>
              </TableHead>
            ))}
            <TableHead className={cn(dataTableHeaderCellClassName, dataTableActionsColumnClassName)}>
              <span className="sr-only">{msg('members.table.actions', 'Actions')}</span>
            </TableHead>
          </TableRow>
        </TableHeader>
      ) : null}
      <TableBody>
        {loading ? <TableSkeletonRows colCount={4} label={msg('members.table.loading', 'Loading members...')} /> : null}
        {!loading && members.length === 0 ? (
          <TableRow>
            <TableCell colSpan={4}>{msg('members.table.empty', 'No members found.')}</TableCell>
          </TableRow>
        ) : null}
        {members.map((member) => (
          <DataTableRow key={member.user_id}>
            <DataTableCell
              edge="start"
              className={cn(dataTablePrimaryColumnClassName, 'max-w-[280px] truncate font-medium')}
            >
              {member.name || member.email}
            </DataTableCell>
            <DataTableCell className={cn(dataTableMetaColumnClassName, 'max-w-[300px] truncate text-muted-foreground')}>
              {member.email}
            </DataTableCell>
            <DataTableCell className={cn(dataTableMetaColumnClassName, 'w-[200px]')}>
              <span className="text-foreground">{workspaceMemberDisplayRole(member, msg)}</span>
            </DataTableCell>
            <DataTableCell edge="end" className={dataTableActionsColumnClassName}>
              {canManage && member.can_remove ? (
                <div className="flex justify-end">
                  <DropdownMenu>
                    <DropdownMenuTrigger
                      render={
                        <MoreActionsButton
                          disabled={pending}
                          label={msg('members.moreActionsFor', `More actions for ${member.name || member.email}`, {
                            name: member.name || member.email,
                          })}
                        />
                      }
                    />
                    <DropdownMenuContent align="end">
                      <DropdownMenuItem variant="destructive" onClick={() => onRemove(member)}>
                        <Trash2 className="size-4" aria-hidden />
                        <span className="whitespace-nowrap">
                          {msg('members.removeFromWorkspace', 'Remove from workspace')}
                        </span>
                      </DropdownMenuItem>
                    </DropdownMenuContent>
                  </DropdownMenu>
                </div>
              ) : null}
            </DataTableCell>
          </DataTableRow>
        ))}
      </TableBody>
    </Table>
  );
}
