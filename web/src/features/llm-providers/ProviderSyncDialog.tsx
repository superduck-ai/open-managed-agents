import { RefreshCw } from 'lucide-react';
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

export function ProviderSyncDialog({
  provider,
  error,
  isPending,
  onClose,
  onConfirm,
}: {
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
  const active = content.provider;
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
            <RefreshCw aria-hidden />
          </AlertDialogMedia>
          <AlertDialogTitle>
            {active
              ? msg('llmModels.syncTitleWithName', 'Sync models for {provider}?', { provider: active.name })
              : msg('llmModels.syncTitle', 'Sync models from upstream?')}
          </AlertDialogTitle>
          <AlertDialogDescription>
            {msg(
              'llmModels.syncDescription',
              'This queries upstream /v1/models and appends new models to this provider while keeping existing models and parameters. At most 100 models are stored per provider.',
            )}
          </AlertDialogDescription>
        </AlertDialogHeader>
        {content.error ? <FieldError>{content.error}</FieldError> : null}
        <AlertDialogFooter>
          <AlertDialogCancel disabled={isPending}>{msg('common.cancel', 'Cancel')}</AlertDialogCancel>
          <AlertDialogAction
            disabled={isPending}
            onClick={() => {
              if (provider) onConfirm(provider);
            }}
          >
            {isPending ? msg('llmModels.syncing', 'Syncing...') : msg('llmModels.syncConfirm', 'Sync now')}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
