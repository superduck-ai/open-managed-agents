import { lazy, Suspense, type ComponentProps } from 'react';

const Editor = lazy(() => import('./AgentConfigEditor').then((m) => ({ default: m.AgentConfigEditor })));

export function LazyAgentConfigEditor(props: ComponentProps<typeof Editor>) {
  const fallback = (
    <div
      id={props.id ?? 'create-agent-config-editor'}
      role="tabpanel"
      className="agent-config-codemirror min-h-0 flex-1 overflow-hidden"
    />
  );
  return (
    <Suspense fallback={fallback}>
      <Editor {...props} />
    </Suspense>
  );
}
