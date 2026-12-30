import { lazy, Suspense, type ComponentProps } from 'react';

const AgentConfigEditorView = lazy(() =>
  import('./AgentConfigEditor').then((module) => ({ default: module.AgentConfigEditor })),
);

export function LazyAgentConfigEditor(props: ComponentProps<typeof AgentConfigEditorView>) {
  return (
    <Suspense
      fallback={
        <div
          id={props.id ?? 'create-agent-config-editor'}
          role="tabpanel"
          className="agent-config-codemirror min-h-0 flex-1 overflow-hidden"
        />
      }
    >
      <AgentConfigEditorView {...props} />
    </Suspense>
  );
}
