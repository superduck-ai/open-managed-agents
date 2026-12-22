import { RefreshCw, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { useI18n } from '../../shared/i18n';
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogMedia,
  AlertDialogTitle,
} from '../../shared/ui/alert-dialog';
import { FieldError } from '../../shared/ui/field';
import type { LLMProvider } from './api';

export function ProviderActionDialog({
  action,
  provider,
  error,
  isPending,
  onClose,
  onConfirm,
}: {
  action: 'delete' | 'sync';
  provider: LLMProvider | null;
  error: string;
  isPending: boolean;
  onClose: () => void;
  onConfirm: (provider: LLMProvider) => void;
}) {
  const { msg } = useI18n();
  const [content, setContent] = useState({ provider, error });
  if (provider && (provider !== content.provider || error !== content.error)) {
    setContent({ provider, error });
  }
  const deleting = action === 'delete';
  const Icon = deleting ? Trash2 : RefreshCw;
  const title = deleting
    ? msg('llmModels.deleteTitle', 'Delete provider?')
    : content.provider
      ? msg('llmModels.syncTitleWithName', 'Sync models for {provider}?', { provider: content.provider.name })
      : msg('llmModels.syncTitle', 'Sync models from upstream?');
  const description = deleting
    ? msg(
        'llmModels.deleteDescription',
        'This removes this provider for every workspace in the organization. Its models will stop working immediately.',
      )
    : msg(
        'llmModels.syncDescription',
        'This queries upstream /v1/models and appends new models to this provider while keeping existing models and parameters. At most 100 models are stored per provider.',
      );
  const label = deleting
    ? msg('common.delete', 'Delete')
    : isPending
      ? msg('llmModels.syncing', 'Syncing...')
      : msg('llmModels.syncConfirm', 'Sync now');
  return (
    <AlertDialog
      open={Boolean(provider)}
      onOpenChange={(open, details) => {
        if (!open && isPending) {
          details.cancel();
          return;
        }
        if (!open) onClose();
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogMedia>
            <Icon aria-hidden />
          </AlertDialogMedia>
          <AlertDialogTitle>{title}</AlertDialogTitle>
          <AlertDialogDescription>{description}</AlertDialogDescription>
        </AlertDialogHeader>
        {content.error ? <FieldError>{content.error}</FieldError> : null}
        <AlertDialogFooter>
          <AlertDialogCancel disabled={isPending}>{msg('common.cancel', 'Cancel')}</AlertDialogCancel>
          <AlertDialogAction
            variant={deleting ? 'destructive' : 'default'}
            disabled={isPending}
            onClick={() => {
              if (provider) onConfirm(provider);
            }}
          >
            {label}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
