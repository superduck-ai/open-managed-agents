import { useI18n, useFormatters } from '../../shared/i18n';
import { useEffect, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { useAuth } from '../../shared/auth/context';
import { Button } from '../../shared/ui/button';
import {
  InvitationSwitchError,
  invitationErrorMessage,
  organizationRoleLabel,
  respondToInvitation,
  type Invitation,
} from './api';

type RecoveryState = {
  stage: 'refresh' | 'resolve';
  action: 'accept' | 'decline' | null;
  invitation?: Invitation;
  remaining?: number;
  retryLabel: string;
};

export function InvitationList({
  invitations,
  error,
  loading,
  retry,
  onResolved,
  standalone = false,
  onProcessingChange,
}: {
  invitations?: Invitation[];
  error: unknown;
  loading: boolean;
  retry: () => void;
  onResolved?: (action: 'accept' | 'decline' | null, remaining: number, invitation?: Invitation) => Promise<void>;
  standalone?: boolean;
  onProcessingChange?: (processing: boolean) => void;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const { account, refresh } = useAuth();
  const queryClient = useQueryClient();
  const [pending, setPending] = useState<string | null>(null);
  const [retrying, setRetrying] = useState(false);
  const [actionError, setActionError] = useState<string | null>(null);
  const [recovery, setRecovery] = useState<RecoveryState | null>(null);
  const queryKey = ['invitations', account?.uuid];

  const resolveAfterRefresh = async (
    action: 'accept' | 'decline' | null,
    remaining: number,
    invitation?: Invitation,
  ) => {
    setRecovery(null);
    setActionError(null);
    try {
      await onResolved?.(action, remaining, invitation);
    } catch (cause) {
      const isSwitchError = cause instanceof InvitationSwitchError;
      setRecovery({
        stage: 'resolve',
        action,
        invitation,
        remaining,
        retryLabel: isSwitchError
          ? msg('invitations.retrySwitch', 'Retry switch')
          : msg('invitations.retryRefresh', 'Retry refresh'),
      });
      setActionError(
        isSwitchError
          ? cause.message
          : invitationErrorMessage(
              cause,
              msg('invitations.returnFailed', 'Could not return to the console. Try again.'),
              msg,
            ),
      );
    }
  };

  const refreshAfterResponse = async (action: 'accept' | 'decline' | null, invitation?: Invitation) => {
    setRecovery(null);
    setActionError(null);
    try {
      await Promise.all([refresh(), queryClient.invalidateQueries({ queryKey, exact: true }, { throwOnError: true })]);
    } catch (cause) {
      setRecovery({
        stage: 'refresh',
        action,
        invitation,
        retryLabel: msg('invitations.retryRefresh', 'Retry refresh'),
      });
      setActionError(
        invitationErrorMessage(
          cause,
          msg(
            'invitations.refreshFailed',
            'The invitation was processed, but account information could not be refreshed. Retry the refresh.',
          ),
          msg,
        ),
      );
      return;
    }
    const remaining = queryClient.getQueryData<{ data: Invitation[] }>(queryKey)?.data.length;
    if (remaining !== undefined) await resolveAfterRefresh(action, remaining, invitation);
  };

  const retryRecovery = async () => {
    if (!recovery || pending || retrying) return;
    setRetrying(true);
    onProcessingChange?.(true);
    try {
      if (recovery.stage === 'resolve' && recovery.remaining !== undefined) {
        await resolveAfterRefresh(recovery.action, recovery.remaining, recovery.invitation);
      } else {
        await refreshAfterResponse(recovery.action, recovery.invitation);
      }
    } finally {
      setRetrying(false);
      onProcessingChange?.(false);
    }
  };

  useEffect(() => {
    if (!standalone || loading || error || pending || retrying || recovery || invitations?.length !== 0) return;
    void onResolved?.(null, 0).catch((cause) => {
      setRecovery({
        stage: 'resolve',
        action: null,
        remaining: 0,
        retryLabel: msg('invitations.retryRefresh', 'Retry refresh'),
      });
      setActionError(
        invitationErrorMessage(
          cause,
          msg('invitations.returnFailed', 'Could not return to the console. Try again.'),
          msg,
        ),
      );
    });
  }, [standalone, loading, error, pending, retrying, recovery, invitations, onResolved, msg]);

  const respond = async (invitation: Invitation, action: 'accept' | 'decline') => {
    if (pending || retrying || recovery) return;
    setPending(invitation.id);
    onProcessingChange?.(true);
    setActionError(null);
    try {
      const result = await respondToInvitation(invitation.id, action);
      const resolvedInvitation = {
        ...invitation,
        organization_uuid: result.organization_uuid || invitation.organization_uuid,
      };
      await queryClient.cancelQueries({ queryKey, exact: true });
      queryClient.setQueryData<{ data: Invitation[] }>(queryKey, (current) => ({
        data: current?.data.filter((item) => item.id !== result.id) ?? [],
      }));
      await refreshAfterResponse(action, resolvedInvitation);
    } catch (cause) {
      setActionError(invitationErrorMessage(cause, undefined, msg));
    } finally {
      setPending(null);
      onProcessingChange?.(false);
    }
  };

  const actionsDisabled = Boolean(pending) || retrying || Boolean(recovery);

  return (
    <div
      className={`subtle-scrollbar min-h-0 min-w-0 space-y-3 overflow-y-auto text-sm [overflow-wrap:anywhere] ${standalone ? 'max-h-[60vh]' : ''}`}
    >
      {loading && <p role="status">{msg('invitations.loading', 'Loading invitations…')}</p>}
      {error ? (
        <div role="alert" className="space-y-3">
          <p>{invitationErrorMessage(error, msg('invitations.loadFailed', 'Invitations could not be loaded.'), msg)}</p>
          <Button variant="outline" onClick={retry}>
            {msg('common.retry', 'Retry')}
          </Button>
        </div>
      ) : null}
      {actionError && (
        <p role="alert" className="text-destructive">
          {actionError}
        </p>
      )}
      {recovery && (
        <Button variant="outline" disabled={retrying} onClick={() => void retryRecovery()}>
          {recovery.retryLabel}
        </Button>
      )}
      {!loading && !error && !recovery && !invitations?.length && (
        <p>{msg('invitations.empty', 'No pending invitations.')}</p>
      )}
      {invitations?.map((invitation) => (
        <div
          key={invitation.id}
          className={standalone ? 'space-y-4 py-3' : 'space-y-2 rounded-md border-[0.5px] border-border p-3'}
        >
          <p className="break-words font-medium">
            {standalone
              ? msg('invitations.invitedToJoin', 'An administrator invited you to join {organization}.', {
                  organization: invitation.organization_name,
                })
              : invitation.organization_name}
          </p>
          <div
            className={`flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground ${standalone ? 'justify-center' : ''}`}
          >
            <span>{organizationRoleLabel(invitation.role, msg)}</span>
            <span>
              {msg('invitations.expiresAt', 'Expires {date}', {
                date: formatters.date(invitation.expires_at, { dateStyle: 'medium', timeStyle: 'short' }),
              })}
            </span>
          </div>
          <div className={standalone ? 'mx-auto flex max-w-xs flex-col gap-2' : 'flex gap-2'}>
            <Button disabled={actionsDisabled} onClick={() => void respond(invitation, 'accept')}>
              {msg('invitations.accept', 'Accept')}
            </Button>
            <Button
              variant={standalone ? 'link' : 'outline'}
              disabled={actionsDisabled}
              onClick={() => void respond(invitation, 'decline')}
            >
              {msg('invitations.decline', 'Decline')}
            </Button>
          </div>
        </div>
      ))}
    </div>
  );
}
