import { Suspense, lazy, useState } from 'react';
import { hasScopeUnsavedChanges } from '../../shared/organizations/unsaved';
import { OptionalLazyBoundary } from '../../shared/ui/optional-lazy-boundary';

const LazyScopeConfirmationDialog = lazy(() =>
  import('./ScopeConfirmationDialog').then((module) => ({ default: module.ScopeConfirmationDialog })),
);

export function useScopeConfirmation() {
  const [pending, setPending] = useState<(() => void) | null>(null);
  const request = (action: () => void) => {
    if (hasScopeUnsavedChanges()) setPending(() => action);
    else action();
  };
  const dialog = pending ? (
    <OptionalLazyBoundary>
      <Suspense fallback={null}>
        <LazyScopeConfirmationDialog
          open
          onCancel={() => setPending(null)}
          onConfirm={() => {
            const action = pending;
            setPending(null);
            action?.();
          }}
        />
      </Suspense>
    </OptionalLazyBoundary>
  ) : null;
  return { request, dialog };
}
