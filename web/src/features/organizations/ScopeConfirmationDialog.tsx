import { useI18n } from '../../shared/i18n';
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '../../shared/ui/alert-dialog';

export function ScopeConfirmationDialog({
  open,
  onCancel,
  onConfirm,
}: {
  open: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const { msg } = useI18n();
  return (
    <AlertDialog
      open={open}
      onOpenChange={(nextOpen) => {
        if (!nextOpen) onCancel();
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{msg('organizations.unsaved.title', 'Discard unsaved changes?')}</AlertDialogTitle>
          <AlertDialogDescription>
            {msg(
              'organizations.unsaved.description',
              'Switching organizations or workspaces closes this page and discards unsaved changes.',
            )}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>{msg('organizations.unsaved.keepEditing', 'Keep editing')}</AlertDialogCancel>
          <AlertDialogAction onClick={onConfirm}>
            {msg('organizations.unsaved.switch', 'Discard and switch')}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
