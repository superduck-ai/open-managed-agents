import { lazyExport } from '../../../shared/lib/lazy';

export const LazyAgentConfigEditor = lazyExport(
  () => import('./AgentConfigEditor'),
  'AgentConfigEditor',
  (props) => (
    <div
      id={props.id ?? 'create-agent-config-editor'}
      role="tabpanel"
      className="agent-config-codemirror min-h-0 flex-1 overflow-hidden"
    />
  ),
);
