import { useQuery } from '@tanstack/react-query';
import { type ComponentProps, useEffect, useRef, useState } from 'react';
import { useI18n } from '../../../shared/i18n';
import type { Workspace } from '../../../shared/workspaces/api';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { Button } from '../../../shared/ui/button';
import { Dialog, DialogClose, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '../../../shared/ui/dialog';
import { Label } from '../../../shared/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '../../../shared/ui/select';
import { listWorkspaceMemberCandidates, type WorkspaceMemberCandidate } from './api';
import { workspaceFilterId } from './memberWorkspaceFilter';

export function AddWorkspaceMemberDialog({
  orgUuid,
  workspaces,
  initialWorkspaceId,
  returnFocus,
  open,
  onClose,
  onAdd,
  pending,
  error,
}: {
  orgUuid: string;
  workspaces: Workspace[];
  initialWorkspaceId?: string;
  returnFocus?: ComponentProps<typeof DialogContent>['finalFocus'];
  open: boolean;
  onClose: () => void;
  onAdd: (workspaceId: string, userId: string) => void;
  pending: boolean;
  error?: string;
}) {
  const { msg } = useI18n();
  const [dialogOpen, setDialogOpen] = useState(open);
  const [workspaceId, setWorkspaceId] = useState(() => resolveInitialWorkspaceId(workspaces, initialWorkspaceId));
  const [userId, setUserId] = useState('');
  const wasOpenRef = useRef(open);

  useEffect(() => {
    setDialogOpen(open);
    if (open && !wasOpenRef.current) {
      setWorkspaceId(resolveInitialWorkspaceId(workspaces, initialWorkspaceId));
      setUserId('');
    }
    wasOpenRef.current = open;
  }, [initialWorkspaceId, open, workspaces]);

  useEffect(() => {
    if (!open) {
      return;
    }
    const stillAvailable = workspaces.some((workspace) => workspaceFilterId(workspace) === workspaceId);
    if (!stillAvailable) {
      setWorkspaceId(resolveInitialWorkspaceId(workspaces, initialWorkspaceId));
      setUserId('');
    }
  }, [initialWorkspaceId, open, workspaceId, workspaces]);

  const candidates = useQuery({
    queryKey: ['console', 'workspace-member-candidates', orgUuid, workspaceId],
    queryFn: () => listWorkspaceMemberCandidates(orgUuid, workspaceId),
    enabled: open && Boolean(orgUuid && workspaceId),
    retry: false,
  });
  const members = candidates.data ?? [];
  const selected = members.find((candidate) => candidate.user_id === userId);
  const failure = error ?? candidates.error?.message;
  const title = msg('members.addDialog.genericTitle', 'Add member to workspace');

  return (
    <Dialog
      open={dialogOpen}
      onOpenChange={(nextOpen, details) => {
        if (!nextOpen && pending) {
          details.cancel();
          return;
        }
        setDialogOpen(nextOpen);
      }}
      onOpenChangeComplete={(nextOpen) => {
        if (!nextOpen) onClose();
      }}
    >
      <DialogContent
        closeButtonDisabled={pending}
        finalFocus={returnFocus}
        className="grid-rows-[auto_minmax(0,1fr)] max-h-[calc(100dvh-2rem)] gap-0 overflow-clip p-0 sm:max-w-[540px]"
        aria-describedby={undefined}
      >
        <DialogHeader className="min-w-0 px-6 pt-6 pb-4">
          <DialogTitle className="line-clamp-2 break-words pr-6 text-xl leading-7" title={title}>
            {title}
          </DialogTitle>
        </DialogHeader>
        <div className="subtle-scrollbar min-h-0 min-w-0 space-y-4 overflow-y-auto px-6">
          <WorkspaceField
            workspaces={workspaces}
            workspaceId={workspaceId}
            disabled={pending || workspaces.length === 0}
            onChange={(nextWorkspaceId) => {
              setWorkspaceId(nextWorkspaceId);
              setUserId('');
            }}
          />
          <CandidateField
            workspaceSelected={Boolean(workspaceId)}
            members={members}
            userId={userId}
            loading={candidates.isLoading}
            hasError={candidates.isError}
            disabled={pending}
            onChange={setUserId}
          />
          {failure ? (
            <Alert variant="destructive">
              <AlertDescription>{failure}</AlertDescription>
            </Alert>
          ) : null}
        </div>
        <DialogFooter className="px-6 pt-4 pb-6">
          <DialogClose disabled={pending} render={<Button type="button" variant="outline" />}>
            {msg('common.cancel', 'Cancel')}
          </DialogClose>
          <Button disabled={!selected || !workspaceId || pending} onClick={() => onAdd(workspaceId, userId)}>
            {pending ? msg('members.addDialog.adding', 'Adding...') : msg('members.addToWorkspace', 'Add to Workspace')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function WorkspaceField({
  workspaces,
  workspaceId,
  disabled,
  onChange,
}: {
  workspaces: Workspace[];
  workspaceId: string;
  disabled: boolean;
  onChange: (workspaceId: string) => void;
}) {
  const { msg } = useI18n();
  const selectedWorkspace = workspaces.find((workspace) => workspaceFilterId(workspace) === workspaceId);

  return (
    <div className="grid min-w-0 gap-2">
      <Label htmlFor="workspace-member-workspace">{msg('members.addDialog.workspace', 'Workspace')}</Label>
      <Select value={workspaceId || null} onValueChange={(value) => onChange(value ?? '')} disabled={disabled}>
        <SelectTrigger id="workspace-member-workspace" className="w-full">
          <SelectValue placeholder={msg('members.addDialog.selectWorkspace', 'Select workspace')}>
            {selectedWorkspace?.name}
          </SelectValue>
        </SelectTrigger>
        <SelectContent>
          {workspaces.map((workspace) => {
            const id = workspaceFilterId(workspace);
            return (
              <SelectItem key={id} value={id} label={workspace.name} aria-label={workspace.name}>
                <span className="truncate">{workspace.name}</span>
              </SelectItem>
            );
          })}
        </SelectContent>
      </Select>
    </div>
  );
}

function CandidateField({
  workspaceSelected,
  members,
  userId,
  loading,
  hasError,
  disabled,
  onChange,
}: {
  workspaceSelected: boolean;
  members: WorkspaceMemberCandidate[];
  userId: string;
  loading: boolean;
  hasError: boolean;
  disabled: boolean;
  onChange: (userId: string) => void;
}) {
  const { msg } = useI18n();
  const selected = members.find((candidate) => candidate.user_id === userId);
  const unavailable = !workspaceSelected || hasError || members.length === 0;
  const showEmptyNotice = workspaceSelected && !loading && !hasError && members.length === 0;

  return (
    <div className="grid min-w-0 gap-2">
      <Label htmlFor="workspace-member">{msg('members.addDialog.member', 'Member')}</Label>
      <Select
        value={userId || null}
        onValueChange={(value) => onChange(value ?? '')}
        disabled={disabled || loading || unavailable}
      >
        <SelectTrigger id="workspace-member" className="w-full">
          <SelectValue placeholder={msg('members.addDialog.select', 'Select')}>
            {selected ? memberLabel(selected) : undefined}
          </SelectValue>
        </SelectTrigger>
        <SelectContent>
          {members.map((candidate) => (
            <SelectItem
              key={candidate.user_id}
              value={candidate.user_id}
              label={memberLabel(candidate)}
              aria-label={memberLabel(candidate)}
            >
              <span className="flex min-w-0 flex-1 flex-col">
                <span className="truncate">{candidate.name || candidate.email}</span>
                {candidate.name ? (
                  <span className="truncate text-xs text-muted-foreground">{candidate.email}</span>
                ) : null}
              </span>
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {showEmptyNotice ? (
        <p className="text-sm text-muted-foreground">
          {msg('members.addDialog.noEligible', 'No eligible organization members found.')}
        </p>
      ) : null}
    </div>
  );
}

function resolveInitialWorkspaceId(workspaces: Workspace[], initialWorkspaceId?: string) {
  if (initialWorkspaceId) {
    const matched = workspaces.find(
      (workspace) => workspace.id === initialWorkspaceId || workspace.external_id === initialWorkspaceId,
    );
    if (matched) return workspaceFilterId(matched);
  }
  return workspaces[0] ? workspaceFilterId(workspaces[0]) : '';
}

function memberLabel(member: { name: string; email: string }) {
  return member.name ? `${member.name} (${member.email})` : member.email;
}
