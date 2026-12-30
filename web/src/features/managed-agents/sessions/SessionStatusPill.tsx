import { ResourceStatusBadge, type ResourceStatusTone } from '../../../shared/ui/resource-status-badge';

function sessionStatusTone(status: string): ResourceStatusTone {
  const n = status.toLowerCase();
  if (/running|active|运行中|活跃/.test(n)) return 'success';
  if (/error|failed|失败/.test(n)) return 'danger';
  if (/queued|reschedul|等待|排队/.test(n)) return 'warning';
  return 'neutral';
}

export function SessionStatusPill({ status }: { status: string }) {
  return (
    <ResourceStatusBadge tone={sessionStatusTone(status)} className="shrink-0">
      {status}
    </ResourceStatusBadge>
  );
}
