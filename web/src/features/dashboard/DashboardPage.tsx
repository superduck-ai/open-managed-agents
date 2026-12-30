import { lazyExport } from '../../shared/lib/lazy';
import { BatchesPage } from './batches';
import {
  ClaudeCodeSettingsPage,
  ClaudeCodeUsagePage,
  ConsoleFeaturePage,
  PlaygroundPage,
  WorkbenchPage,
} from './feature-pages';
import { FilesPage } from './files';
import { DashboardHome } from './home';
import { RetiredConsolePage } from './RetiredConsolePage';
import { currentSkillId } from './model';

const WorkspaceApiKeysContent = lazyExport(() => import('../settings/WorkspaceApiKeysPage'), 'WorkspaceApiKeysContent');
const WorkspaceWebhooksContent = lazyExport(
  () => import('../settings/WorkspaceWebhooksPage'),
  'WorkspaceWebhooksContent',
);
const SkillsPage = lazyExport(() => import('../skills/WorkspaceSkillsPage'), 'SkillsPage');

type DashboardPageProps = {
  section?: string;
};

export { BatchesPage } from './batches';
export { ConsolePlaceholderPage, MembersPage } from './feature-pages';
export { FilesPage } from './files';

export function DashboardPage({ section = 'dashboard' }: DashboardPageProps) {
  if (section === 'api-keys') {
    return <WorkspaceApiKeysContent />;
  }

  switch (section) {
    case 'dashboard':
      return <DashboardHome />;
    case 'workbench':
      return <WorkbenchPage />;
    case 'playground':
      return <PlaygroundPage />;
    case 'files':
      return <FilesPage />;
    case 'skills':
      return <SkillsPage />;
    case 'skill-new':
      return <SkillsPage initialCreateOpen />;
    case 'skill-detail':
      return <SkillsPage initialSkillId={currentSkillId()} />;
    case 'batches':
      return <BatchesPage />;
    case 'limits':
    case 'service-accounts':
    case 'privacy-controls':
    case 'security':
      return <RetiredConsolePage />;
    case 'webhooks':
      return <WorkspaceWebhooksContent />;
    case 'claude-code-usage':
      return <ClaudeCodeUsagePage />;
    case 'claude-code-settings':
      return <ClaudeCodeSettingsPage />;
    default:
      return <ConsoleFeaturePage section={section} />;
  }
}
