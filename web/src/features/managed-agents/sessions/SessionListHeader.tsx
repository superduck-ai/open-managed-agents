import { Plus, RotateCcw } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import { ResourceFilterDropdown } from '../../../shared/ui/resource-list-controls';
import { ResourcePageHeader } from '../../../shared/ui/resource-page-header';
import type { SessionSortBy } from '../types';

export function SessionListHeader({
  title,
  filters,
  sort,
  loading,
  onSortChange,
  onCreate,
  onRefresh,
}: {
  title: string;
  filters: ReactNode;
  sort: SessionSortBy;
  loading: boolean;
  onSortChange: (value: SessionSortBy) => void;
  onCreate: () => void;
  onRefresh: () => void;
}) {
  const { msg } = useI18n();
  const [sortOpen, setSortOpen] = useState(false);
  const sortOptions = [
    { value: 'updated_at' as const, label: msg('managedAgents.sessions.sortUpdated', 'Last updated') },
    { value: 'created_at' as const, label: msg('managedAgents.sessions.sortCreated', 'Created') },
  ];
  const sortValueLabel =
    sort === 'created_at'
      ? msg('managedAgents.sessions.sortCreated', 'Created')
      : msg('managedAgents.sessions.sortUpdated', 'Last updated');
  return (
    <div className="mb-7" data-testid="session-list-header">
      <ResourcePageHeader
        title={title}
        actions={
          <Button size="lg" onClick={onCreate}>
            <Plus className="size-4" aria-hidden />
            {msg('managedAgents.sessions.createLabel', 'Create session')}
          </Button>
        }
      />
      <div className="flex flex-wrap items-center gap-2">
        {filters}
        <ResourceFilterDropdown
          label={msg('managedAgents.sessions.sort', 'Sort')}
          valueLabel={sortValueLabel}
          options={sortOptions}
          value={sort}
          menu="sort"
          open={sortOpen}
          menuWidthClass="w-[200px]"
          onOpenChange={(next) => setSortOpen(next === 'sort')}
          onSelect={(next) => {
            setSortOpen(false);
            onSortChange(next);
          }}
        />
        <Button
          type="button"
          variant="ghost"
          size="icon-lg"
          className="ml-auto"
          disabled={loading}
          aria-label={msg('common.refresh', 'Refresh')}
          onClick={onRefresh}
        >
          <RotateCcw className="size-4" aria-hidden />
        </Button>
      </div>
    </div>
  );
}
