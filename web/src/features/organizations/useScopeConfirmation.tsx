import { lazy, useState, type ComponentType } from 'react';
import { useI18n } from '../../shared/i18n';
import { hasScopeUnsavedChanges } from '../../shared/organizations/unsaved';
import { LazyDialogErrorFallback, OptionalLazyBoundary } from '../../shared/ui/optional-lazy-boundary';

type ScopeConfirmationDialogProps = {
  open: boolean;
  onCancel: () => void;
  onConfirm: () => void;
};

const LazyScopeConfirmationDialog = lazy(() =>
  import('./ScopeConfirmationDialog').then((module) => ({ default: module.ScopeConfirmationDialog })),
);

export function useScopeConfirmation(
  DialogComponent: ComponentType<ScopeConfirmationDialogProps> = LazyScopeConfirmationDialog,
) {
  const { msg } = useI18n();
  const [pending, setPending] = useState<(() => void) | null>(null);
  const request = (action: () => void) => {
    if (hasScopeUnsavedChanges()) setPending(() => action);
    else action();
  };
  const dialog = pending ? (
    <OptionalLazyBoundary
      fallback={(reset) => (
        <LazyDialogErrorFallback
          title={msg('organizations.unsaved.loadFailedTitle', 'Could not load confirmation dialog')}
          description={msg(
            'organizations.unsaved.loadFailedBody',
            'Your unsaved changes are still protected. Reload the page or return to editing.',
          )}
          dismissLabel={msg('organizations.unsaved.keepEditing', 'Keep editing')}
          reloadLabel={msg('common.reloadPage', 'Reload page')}
          onDismiss={() => {
            setPending(null);
            reset();
          }}
        />
      )}
    >
      <DialogComponent
        open
        onCancel={() => setPending(null)}
        onConfirm={() => {
          const action = pending;
          setPending(null);
          action?.();
        }}
      />
    </OptionalLazyBoundary>
  ) : null;
  return { request, dialog };
}
