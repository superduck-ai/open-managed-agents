import { X } from 'lucide-react';
import { useI18n } from '../../shared/i18n';
import type { Workspace } from '../../shared/workspaces/api';
import { Button } from '../../shared/ui/button';
import { Input } from '../../shared/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '../../shared/ui/select';
import { workspaceFilterId } from './workspace-members/memberWorkspaceFilter';

export type MemberWorkspaceFilterProps = {
  value: string;
  workspaces: Workspace[];
  onChange: (workspaceId: string) => void;
};

export function MemberDirectoryFilters({
  search,
  onSearch,
  role,
  onRole,
  roles,
  roleLabelPrefix = 'members.workspaceRole',
  workspaceFilter,
}: {
  search: string;
  onSearch: (value: string) => void;
  role: string;
  onRole: (value: string) => void;
  roles: readonly { value: string; label: string }[];
  roleLabelPrefix?: string;
  workspaceFilter?: MemberWorkspaceFilterProps;
}) {
  const { msg } = useI18n();
  const selectedWorkspace = workspaceFilter?.workspaces.find(
    (workspace) => workspaceFilterId(workspace) === workspaceFilter.value || workspace.id === workspaceFilter.value,
  );

  return (
    <div className="mb-4 flex flex-wrap items-center gap-2">
      {workspaceFilter ? (
        <div className="flex items-center gap-1">
          <Select
            value={selectedWorkspace ? workspaceFilterId(selectedWorkspace) : 'all'}
            onValueChange={(value) => {
              if (value) workspaceFilter.onChange(value);
            }}
          >
            <SelectTrigger aria-label={msg('members.workspaceFilterLabel', 'Workspace')} className="w-auto min-w-36">
              <span className="text-muted-foreground">{msg('members.workspaceFilterLabel', 'Workspace')}</span>
              <SelectValue className="font-medium text-foreground">
                {selectedWorkspace ? selectedWorkspace.name : msg('members.workspaceFilterAll', 'All')}
              </SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">{msg('members.workspaceFilterAll', 'All')}</SelectItem>
              {workspaceFilter.workspaces.map((workspace) => {
                const value = workspaceFilterId(workspace);
                return (
                  <SelectItem key={value} value={value}>
                    {workspace.name}
                  </SelectItem>
                );
              })}
            </SelectContent>
          </Select>
          {selectedWorkspace ? (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-8 text-muted-foreground"
              aria-label={msg('members.workspaceFilterClear', 'Clear workspace filter')}
              onClick={() => workspaceFilter.onChange('all')}
            >
              <X className="size-4" aria-hidden />
            </Button>
          ) : null}
        </div>
      ) : null}
      <Input
        aria-label={msg('members.search', 'Search members')}
        placeholder={msg('members.searchPlaceholder', 'Search by name or email')}
        className="w-full sm:w-80"
        value={search}
        onChange={(event) => onSearch(event.target.value)}
      />
      <Select
        value={role}
        onValueChange={(value) => {
          if (value) onRole(value);
        }}
      >
        <SelectTrigger aria-label={msg('members.roleFilterLabel', 'Role')} className="w-auto min-w-28">
          <span className="text-muted-foreground">{msg('members.roleFilterLabel', 'Role')}</span>
          <SelectValue className="font-medium text-foreground">
            {role === 'all'
              ? msg('members.roleFilterAll', 'All')
              : msg(`${roleLabelPrefix}.${role}`, roles.find((option) => option.value === role)?.label ?? role)}
          </SelectValue>
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="all">{msg('members.roleFilterAll', 'All')}</SelectItem>
          {roles.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {msg(`${roleLabelPrefix}.${option.value}`, option.label)}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}
