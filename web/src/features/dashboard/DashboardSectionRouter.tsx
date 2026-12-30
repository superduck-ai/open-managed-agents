import type { ComponentType } from 'react';
import { lazyRoute } from '../../app/lazy-route';
import { dashboardSectionLoaders } from '../../app/route-preload';
import {
  ClaudeCodeSettingsPage,
  ClaudeCodeUsagePage,
  ConsoleFeaturePage,
  PlaygroundPage,
  WorkbenchPage,
} from './feature-pages';
import { RetiredConsolePage } from './RetiredConsolePage';
import { currentSkillId } from './workspace-scope';

type DashboardPageProps = {
  section?: string;
};

const LazyDashboardHome = lazyRoute(dashboardSectionLoaders.home, (m) => m.DashboardHome);
const LazyBatchesPage = lazyRoute(dashboardSectionLoaders.batches, (m) => m.BatchesPage);
const LazyFilesPage = lazyRoute(dashboardSectionLoaders.files, (m) => m.FilesPage);
const LazySkillsPage = lazyRoute(
  dashboardSectionLoaders.skills,
  (m): ComponentType<{ initialCreateOpen?: boolean; initialSkillId?: string }> => m.SkillsPage,
);
const LazyWorkspaceApiKeysContent = lazyRoute(
  () => import('../settings/WorkspaceApiKeysPage'),
  (m) => m.WorkspaceApiKeysContent,
);
const LazyWorkspaceWebhooksContent = lazyRoute(
  () => import('../settings/WorkspaceWebhooksPage'),
  (m) => m.WorkspaceWebhooksContent,
);

export function DashboardPage({ section = 'dashboard' }: DashboardPageProps) {
  if (section === 'api-keys') {
    return <LazyWorkspaceApiKeysContent />;
  }

  switch (section) {
    case 'dashboard':
      return <LazyDashboardHome />;
    case 'workbench':
      return <WorkbenchPage />;
    case 'playground':
      return <PlaygroundPage />;
    case 'files':
      return <LazyFilesPage />;
    case 'skills':
      return <LazySkillsPage />;
    case 'skill-new':
      return <LazySkillsPage initialCreateOpen />;
    case 'skill-detail':
      return <LazySkillsPage initialSkillId={currentSkillId()} />;
    case 'batches':
      return <LazyBatchesPage />;
    case 'limits':
    case 'service-accounts':
    case 'privacy-controls':
    case 'security':
      return <RetiredConsolePage />;
    case 'webhooks':
      return <LazyWorkspaceWebhooksContent />;
    case 'claude-code-usage':
      return <ClaudeCodeUsagePage />;
    case 'claude-code-settings':
      return <ClaudeCodeSettingsPage />;
    default:
      return <ConsoleFeaturePage section={section} />;
  }
}
