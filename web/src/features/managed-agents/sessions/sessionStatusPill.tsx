import { ResourceStatusBadge, type ResourceStatusTone } from '../../../shared/ui/resource-status-badge';

function sessionStatusTone(status: string): ResourceStatusTone {
  const normalized = status.toLowerCase();
  if (
    normalized.includes('running') ||
    normalized.includes('active') ||
    normalized.includes('运行中') ||
    normalized.includes('活跃')
  ) {
    return 'success';
  }
  if (normalized.includes('error') || normalized.includes('failed') || normalized.includes('失败')) {
    return 'danger';
  }
  if (
    normalized.includes('queued') ||
    normalized.includes('reschedul') ||
    normalized.includes('等待') ||
    normalized.includes('排队')
  ) {
    return 'warning';
  }
  return 'neutral';
}

export function SessionStatusPill({ status }: { status: string }) {
  return (
    <ResourceStatusBadge tone={sessionStatusTone(status)} className="shrink-0">
      {status}
    </ResourceStatusBadge>
  );
}
