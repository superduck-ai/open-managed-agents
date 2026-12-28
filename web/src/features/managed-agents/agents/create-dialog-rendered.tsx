import { documentationHref } from '../../../shared/documentation';
import { useQuery } from '@tanstack/react-query';
import { Check, ChevronDown, ChevronRight, ExternalLink, X } from 'lucide-react';
import { useContext, useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { AuthContext } from '../../../shared/auth/context';
import { useI18n } from '../../../shared/i18n';
import { listAllWorkspaceMCPServers } from '../../../shared/api/workspaceMCPServers';
import { cn } from '../../../shared/lib/utils';
import { skillSourceLabel } from '../../../shared/lib/skill-source';
import { Badge } from '../../../shared/ui/badge';
import { Button } from '../../../shared/ui/button';
import {
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
} from '../../../shared/ui/command';
import { Input } from '../../../shared/ui/input';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import { RadioGroup, RadioGroupItem } from '../../../shared/ui/radio-group';
import { Separator } from '../../../shared/ui/separator';
import { Textarea } from '../../../shared/ui/textarea';
import { type CreateAgentInput } from '../types';
import { listMcpTunnels, probeMcpTunnel } from '../../mcp-tunnels/api';
import { listCreateAgentSkills, loadMcpDirectoryServers } from './create-dialog-api';
import {
  MAX_AGENT_SKILLS,
  type AgentModelOption,
  selectedSkillReferences,
  toggleSkill,
  updateDraftModelID,
} from './create-dialog-model';
import {
  agentEffortLevel,
  agentModelEffort,
  effortChoices,
  isUnsupportedStoredEffort,
  modelEffortLabel,
  modelOptionKeepsEffort,
  updateAgentModelEffort,
  type AgentEffortLevel,
  type AgentModelEffort,
} from './model-effort';
import { CreateDialogPicker } from './create-dialog-picker';
import { CreateDialogToolsEditor } from './create-dialog-tools-editor';
import { CreatePageSection } from './create-page-section';
import { SubagentsEditor } from './subagents-editor';
import { subagentSettings } from './subagents-model';

export function AgentConfigRenderedEditor({
  orgUuid,
  workspaceId,
  draft,
  modelOptions,
  viewSwitcher,
  onPendingTunnelChange,
  tunnelSelectionResetKey,
  compact,
  onChange,
}: {
  orgUuid?: string;
  workspaceId: string;
  draft: CreateAgentInput;
  modelOptions: AgentModelOption[];
  viewSwitcher?: ReactNode;
  onPendingTunnelChange?: (pending: boolean) => void;
  tunnelSelectionResetKey?: number;
  compact?: boolean;
  onChange: (next: CreateAgentInput) => void;
}) {
  const { locale, msg } = useI18n();
  const systemPromptId = useId();
  const presentation = renderedEditorPresentation(compact === true);
  const csrfToken = useContext(AuthContext)?.csrfToken;
  const skillsQuery = useQuery({
    queryKey: ['skills', workspaceId, 'agent-config-picker'],
    queryFn: () => listCreateAgentSkills(workspaceId),
    retry: false,
  });
  const directoryQuery = useQuery({
    queryKey: ['managed-agents', 'mcp-directory', 'agent-config'],
    queryFn: loadMcpDirectoryServers,
    retry: false,
  });
  const workspaceServersQuery = useQuery({
    queryKey: ['workspace-mcp-servers', orgUuid ?? '', workspaceId, 'agent-picker'],
    queryFn: () => listAllWorkspaceMCPServers(orgUuid ?? '', workspaceId),
    enabled: Boolean(orgUuid && workspaceId),
    retry: false,
  });
  const tunnelsQuery = useQuery({
    queryKey: ['console-mcp-tunnels', orgUuid, workspaceId, false],
    queryFn: () => listMcpTunnels(orgUuid ?? '', workspaceId, false),
    enabled: Boolean(orgUuid && workspaceId),
    retry: false,
  });
  const refetchSkills = skillsQuery.refetch;
  const refetchWorkspaceServers = workspaceServersQuery.refetch;

  useEffect(() => {
    const refresh = () => {
      void refetchSkills();
      void refetchWorkspaceServers();
    };
    window.addEventListener('focus', refresh);
    return () => window.removeEventListener('focus', refresh);
  }, [refetchSkills, refetchWorkspaceServers]);

  const selectedSkills = selectedSkillReferences(draft);
  const skillOptions = skillsQuery.data ?? [];
  const skillPickerOptions = skillOptions.map((skill) => ({
    id: skill.id,
    label: skill.displayTitle,
    description: `${skillSourceLabel(skill.source, msg) ?? skill.source}  ${skill.id}`,
    disabled:
      selectedSkills.length >= MAX_AGENT_SKILLS && !selectedSkills.some((reference) => reference.skill_id === skill.id),
  }));
  const mcpServers = [
    ...(tunnelsQuery.data ?? []).map((tunnel) => ({
      slug: tunnel.id,
      displayName: tunnel.display_name || tunnel.id,
      url: tunnel.mcp_url,
      toolNames: [],
      source: 'tunnel' as const,
      group: msg('managedAgents.agents.createDialog.privateTunnels', 'Private tunnels'),
      tunnel: {
        id: tunnel.id,
        connectionState: tunnel.connection.state,
        channels: tunnel.connection.channels.map((channel) => channel.name),
      },
    })),
    ...(directoryQuery.data ?? []).map((server) => ({
      ...server,
      source: 'directory' as const,
      group: msg('managedAgents.agents.createDialog.mcpDirectory', 'MCP directory'),
    })),
  ];
  const mcpSourcesLoading = mcpServers.length === 0 && (directoryQuery.isLoading || tunnelsQuery.isLoading);
  const mcpSourcesUnavailable =
    mcpServers.length === 0 && !mcpSourcesLoading && (directoryQuery.isError || tunnelsQuery.isError);

  return (
    <div className={presentation.container}>
      <CreateDialogSection compact={compact} title={msg('managedAgents.agents.createDialog.general', 'General')}>
        <div className={cn('space-y-4', presentation.generalFields)}>
          <label className="grid gap-2 text-sm font-medium">
            <span>{msg('managedAgents.common.name', 'Name')}</span>
            <Input
              className="h-10"
              value={draft.name}
              aria-invalid={!draft.name.trim()}
              onChange={(event) => onChange({ ...draft, name: event.target.value })}
            />
          </label>
          <label className="grid gap-2 text-sm font-medium">
            <span>{msg('managedAgents.common.model', 'Model')}</span>
            <ModelPicker
              compact={compact === true}
              model={draft.model}
              options={modelOptions}
              onChange={(model) => onChange({ ...draft, model })}
            />
          </label>
          <label className="grid gap-2 text-sm font-medium">
            <span>{msg('managedAgents.agents.createDialog.optionalDescription', 'Description (optional)')}</span>
            <Textarea
              className={presentation.description}
              value={draft.description ?? ''}
              onChange={(event) => onChange({ ...draft, description: event.target.value || null })}
            />
          </label>
          <div className="grid gap-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label htmlFor={systemPromptId} className="text-sm font-medium">
                {msg('managedAgents.agents.createDialog.optionalSystemPrompt', 'System prompt (optional)')}
              </label>
              {viewSwitcher}
            </div>
            <Textarea
              id={systemPromptId}
              className={presentation.system}
              value={draft.system ?? ''}
              onChange={(event) => onChange({ ...draft, system: event.target.value || null })}
            />
          </div>
        </div>
      </CreateDialogSection>

      <Separator className={presentation.separator} />
      <CreateDialogSection
        compact={compact}
        collapsible={compact}
        className={presentation.multiagentOrder}
        summary={
          subagentSettings(draft).type === 'enabled'
            ? msg('managedAgents.agents.createDialog.subagentsOn', 'Subagents on')
            : selectedConfigurationSummary(0, msg)
        }
        title={msg('managedAgents.agents.createDialog.multiagent', 'Multiagent')}
        description={msg(
          'managedAgents.agents.createDialog.multiagentDescription',
          'Subagents this agent can hand work to.',
        )}
        learnMore={documentationHref('multiagent-orchestration', locale)}
      >
        <SubagentsEditor draft={draft} workspaceId={workspaceId} orgUuid={orgUuid} onChange={onChange} />
      </CreateDialogSection>

      <Separator className={presentation.separator} />
      <CreateDialogSection
        compact={compact}
        collapsible={compact}
        className={presentation.skillsOrder}
        summary={selectedConfigurationSummary(selectedSkills.length, msg)}
        title={msg('managedAgents.agents.createDialog.skills', 'Skills')}
        description={msg(
          'managedAgents.agents.createDialog.skillsDescription',
          'Packaged instructions and scripts this agent loads when it needs them.',
        )}
        learnMore={documentationHref('skills', locale)}
      >
        <SelectedPills
          items={selectedSkills.map((reference) => {
            const skill = skillOptions.find((candidate) => candidate.id === reference.skill_id);
            const label = skill?.displayTitle
              ? skill.displayTitle
              : skillsQuery.isSuccess
                ? `${reference.skill_id} (${msg('managedAgents.agents.detail.skillUnavailableBadge', 'Unavailable')})`
                : reference.skill_id;
            return { id: reference.skill_id, label };
          })}
          onRemove={(id) => {
            const skill = skillOptions.find((candidate) => candidate.id === id);
            if (skill) {
              onChange(toggleSkill(draft, skill));
            } else {
              onChange({ ...draft, skills: selectedSkills.filter((reference) => reference.skill_id !== id) });
            }
          }}
        />
        <CreateDialogPicker
          label={msg('managedAgents.agents.createDialog.addSkill', 'Add skill')}
          placeholder={msg('managedAgents.agents.createDialog.addSkill', 'Add skill')}
          searchPlaceholder={msg('managedAgents.agents.createDialog.searchSkills', 'Search skills...')}
          emptyLabel={msg('managedAgents.agents.createDialog.noSkills', 'No skills found.')}
          options={skillPickerOptions}
          selectedIds={selectedSkills.map((reference) => reference.skill_id)}
          loading={skillsQuery.isLoading}
          error={skillsQuery.isError}
          onRetry={() => void skillsQuery.refetch()}
          onToggle={(id) => {
            const skill = skillOptions.find((candidate) => candidate.id === id);
            if (skill) {
              onChange(toggleSkill(draft, skill));
            }
          }}
          createLabel={msg('skills.create', 'Create skill')}
          onCreate={() => openInNewTab(skillCreateHref(workspaceId))}
        />
      </CreateDialogSection>

      <Separator className={presentation.separator} />
      <CreateDialogSection
        compact={compact}
        collapsible={compact}
        className={presentation.toolsOrder}
        summary={toolConfigurationSummary(draft, msg)}
        title={msg('managedAgents.agents.createDialog.tools', 'Tools')}
        description={msg(
          'managedAgents.agents.createDialog.toolsDescription',
          'Everything this agent can call: built-in tools, MCP servers, and existing custom tools.',
        )}
        learnMore={documentationHref('tools', locale)}
      >
        <CreateDialogToolsEditor
          draft={draft}
          directoryServers={mcpServers}
          directoryLoading={mcpSourcesLoading}
          directoryError={mcpSourcesUnavailable}
          workspaceServers={workspaceServersQuery.data?.data ?? []}
          workspaceServersLoading={workspaceServersQuery.isLoading}
          workspaceServersError={workspaceServersQuery.isError}
          onRetryWorkspaceServers={() => void workspaceServersQuery.refetch()}
          onCreateWorkspaceServer={() => openInNewTab(mcpServerCreateHref(workspaceId))}
          onRetryDirectory={() => {
            void directoryQuery.refetch();
            void tunnelsQuery.refetch();
          }}
          onProbeTunnel={async (tunnelId, channel) => {
            const result = await probeMcpTunnel(orgUuid ?? '', workspaceId, tunnelId, channel, csrfToken);
            return result.tools.map((tool) => ({ name: tool.name, description: tool.description }));
          }}
          onPendingTunnelChange={onPendingTunnelChange}
          selectionResetKey={tunnelSelectionResetKey}
          onChange={onChange}
        />
      </CreateDialogSection>
    </div>
  );
}

function CreateDialogSection({
  title,
  description,
  learnMore,
  compact = false,
  collapsible = false,
  summary,
  className,
  children,
}: {
  title: string;
  description?: string;
  learnMore?: string;
  compact?: boolean;
  collapsible?: boolean;
  summary?: ReactNode;
  className?: string;
  children: ReactNode;
}) {
  const { msg } = useI18n();
  if (collapsible)
    return (
      <CreatePageSection
        title={title}
        description={description}
        learnMore={learnMore}
        summary={summary}
        className={className}
      >
        {children}
      </CreatePageSection>
    );
  return (
    <section
      className={cn(
        'grid gap-5 md:gap-6',
        compact
          ? 'border-b-[0.5px] border-border py-4 md:grid-cols-[244px_minmax(0,1fr)]'
          : 'py-8 md:grid-cols-[220px_minmax(0,1fr)]',
        className,
      )}
    >
      <div>
        <h3 className={compact ? 'text-sm font-medium' : 'text-sm font-semibold'}>{title}</h3>
        {description ? <p className="mt-2 max-w-64 text-sm leading-6 text-muted-foreground">{description}</p> : null}
        {learnMore ? (
          <a
            href={learnMore}
            target="_blank"
            rel="noreferrer"
            className="mt-1 inline-flex items-center gap-1 text-sm text-primary underline-offset-4 hover:underline"
          >
            {msg('common.learnMore', 'Learn more')}
            <ExternalLink className="size-3.5" aria-hidden />
          </a>
        ) : null}
      </div>
      <div className="min-w-0">{children}</div>
    </section>
  );
}

function ModelPicker({
  options,
  model,
  compact,
  onChange,
}: {
  options: AgentModelOption[];
  compact: boolean;
  model: CreateAgentInput['model'];
  onChange: (model: CreateAgentInput['model']) => void;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const value = typeof model === 'string' ? model : model.id;
  const effort = agentModelEffort(model);
  const normalizedOptions = useMemo((): AgentModelOption[] => {
    if (options.some((option) => option.id === value)) {
      return options;
    }
    return [{ id: value, displayName: value }, ...options];
  }, [options, value]);
  const selected = normalizedOptions.find((option) => option.id === value);
  const effortLevels = effortChoices(selected?.effort, effort);
  const effortConflict = isUnsupportedStoredEffort(selected?.effort, effort);
  const effortSuffix = effortSummaryText(msg, effort, effortConflict);
  return (
    <Popover
      open={open}
      onOpenChange={(next, details) => {
        if (!next && details.reason !== 'escape-key' && eventTargetsEffortFlyout(details.event)) {
          details.cancel();
          return;
        }
        setOpen(next);
      }}
    >
      <PopoverTrigger
        render={
          <Button
            type="button"
            variant="outline"
            role="combobox"
            aria-label={msg('managedAgents.common.model', 'Model')}
            aria-expanded={open}
            className={cn(
              'w-full justify-between font-normal',
              compact ? 'h-9 max-w-[344px] bg-secondary font-sans' : 'h-10 font-mono',
            )}
          />
        }
      >
        <span className="flex min-w-0 items-center gap-2">
          <span className="truncate">{selected?.displayName || value}</span>
          {effortSuffix ? (
            <span className={cn('shrink-0', effortConflict ? 'text-destructive' : 'text-muted-foreground')}>
              {effortSuffix}
            </span>
          ) : null}
        </span>
        <ChevronDown className="size-4 text-muted-foreground" aria-hidden />
      </PopoverTrigger>
      <PopoverContent align="start" className="w-[min(520px,calc(100vw-2rem))] gap-0 p-0">
        <Command
          defaultValue={selected ? `${selected.displayName} ${selected.id}` : undefined}
          label={msg('managedAgents.agents.createDialog.searchModels', 'Search models...')}
        >
          <CommandInput placeholder={msg('managedAgents.agents.createDialog.searchModels', 'Search models...')} />
          <CommandList>
            <CommandEmpty>{msg('managedAgents.agents.createDialog.noModels', 'No models found.')}</CommandEmpty>
            <CommandGroup>
              {normalizedOptions.map((option) => (
                <CommandItem
                  key={option.id}
                  value={`${option.displayName} ${option.id}`}
                  onSelect={() => {
                    if (option.id !== value) {
                      const next = updateDraftModelID(model, option.id);
                      const kept = agentModelEffort(next);
                      onChange(modelOptionKeepsEffort(option, kept) ? next : updateAgentModelEffort(next, null));
                    }
                    setOpen(false);
                  }}
                >
                  <Check className={cn('size-4', value === option.id ? 'opacity-100' : 'opacity-0')} aria-hidden />
                  <span className="min-w-0">
                    <span className="block truncate">{option.displayName}</span>
                    {option.displayName !== option.id ? (
                      <code className="block truncate text-xs text-muted-foreground">{option.id}</code>
                    ) : null}
                  </span>
                </CommandItem>
              ))}
            </CommandGroup>
          </CommandList>
        </Command>
        {effortLevels.length ? (
          <>
            <Separator />
            <ModelEffortSection
              effort={effort}
              levels={effortLevels}
              status={selected?.effort?.status}
              conflict={effortConflict}
              onChange={(next) => onChange(updateAgentModelEffort(model, next))}
              onDismiss={() => setOpen(false)}
            />
          </>
        ) : null}
      </PopoverContent>
    </Popover>
  );
}

function ModelEffortSection({
  effort,
  levels,
  status,
  conflict,
  onChange,
  onDismiss,
}: {
  effort: AgentEffortLevel | undefined;
  levels: readonly AgentEffortLevel[];
  status?: AgentModelEffort['status'];
  conflict: boolean;
  onChange: (effort: AgentEffortLevel | null) => void;
  onDismiss: () => void;
}) {
  const { msg } = useI18n();
  const rowRef = useRef<HTMLDivElement>(null);
  const flyoutRef = useRef<HTMLDivElement>(null);
  const closeTimer = useRef<number | undefined>(undefined);
  const movingToFlyout = useRef(false);
  const onDismissRef = useRef(onDismiss);
  onDismissRef.current = onDismiss;
  const [open, setOpen] = useState(false);
  const [place, setPlace] = useState<EffortFlyoutPlace | null>(null);
  const current = effort
    ? effortValueText(msg, effort, conflict)
    : msg('managedAgents.agents.modelEffort.default', 'Default');

  function cancelClose() {
    window.clearTimeout(closeTimer.current);
  }

  function show() {
    cancelClose();
    if (open) {
      return;
    }
    const row = rowRef.current;
    if (row) {
      setPlace(effortFlyoutPlace(row.getBoundingClientRect(), window.innerWidth, window.innerHeight));
    }
    setOpen(true);
  }

  function hideSoon() {
    cancelClose();
    closeTimer.current = window.setTimeout(() => setOpen(false), 120);
  }

  useEffect(() => () => window.clearTimeout(closeTimer.current), []);

  useLayoutEffect(() => {
    const row = rowRef.current;
    const flyout = flyoutRef.current;
    if (!open || !row || !flyout) return;
    const measured = Math.max(flyout.scrollHeight, flyout.getBoundingClientRect().height);
    if (measured <= 0) return;
    const next = effortFlyoutPlace(row.getBoundingClientRect(), window.innerWidth, window.innerHeight, measured);
    setPlace((currentPlace) =>
      currentPlace &&
      currentPlace.top === next.top &&
      currentPlace.left === next.left &&
      currentPlace.width === next.width &&
      currentPlace.maxHeight === next.maxHeight &&
      currentPlace.side === next.side
        ? currentPlace
        : next,
    );
  }, [open, levels.length, status, conflict]);

  useEffect(() => {
    const flyout = flyoutRef.current;
    if (!open || !flyout) return;
    function onKeyDown(event: KeyboardEvent) {
      if (event.key !== 'Escape') return;
      event.preventDefault();
      onDismissRef.current();
    }
    flyout.addEventListener('keydown', onKeyDown, true);
    return () => flyout.removeEventListener('keydown', onKeyDown, true);
  }, [open]);

  return (
    <div ref={rowRef} className="p-1" onMouseEnter={show} onMouseLeave={hideSoon}>
      <Button
        type="button"
        variant="ghost"
        aria-expanded={open}
        className="h-9 w-full justify-between px-2 font-normal"
        onFocus={show}
        onKeyDown={(event) => {
          if (event.key !== 'Tab' || event.shiftKey) return;
          const radio = effortRadio(flyoutRef.current);
          if (!radio) return;
          event.preventDefault();
          movingToFlyout.current = true;
          radio.focus();
          movingToFlyout.current = false;
        }}
        onBlur={(event) => {
          if (movingToFlyout.current) return;
          const next = event.relatedTarget;
          if (
            next instanceof Node &&
            (event.currentTarget.parentElement?.contains(next) || flyoutRef.current?.contains(next))
          ) {
            return;
          }
          setOpen(false);
        }}
      >
        <span>{msg('managedAgents.agents.modelEffort', 'Thinking effort')}</span>
        <span
          className={cn('ml-auto flex items-center gap-1', conflict ? 'text-destructive' : 'text-muted-foreground')}
        >
          {current}
          <ChevronRight className={cn('size-4', place?.side === 'left' && 'rotate-180')} aria-hidden />
        </span>
      </Button>
      {open && place
        ? createPortal(
            <div
              ref={flyoutRef}
              data-model-effort-flyout=""
              style={{ top: place.top, left: place.left, width: place.width, maxHeight: place.maxHeight }}
              className="fixed z-[60] overflow-y-auto rounded-md bg-popover p-1 shadow-md ring-[0.5px] ring-border"
              onMouseEnter={cancelClose}
              onMouseLeave={hideSoon}
              onKeyDownCapture={(event) => {
                if (event.key !== 'Tab' || !event.shiftKey) return;
                event.preventDefault();
                rowRef.current?.querySelector('button')?.focus();
              }}
            >
              <RadioGroup
                aria-label={msg('managedAgents.agents.modelEffort', 'Thinking effort')}
                value={effort ?? 'default'}
                onValueChange={(value) => onChange(agentEffortLevel(value) ?? null)}
                className="gap-0"
              >
                <p className="px-2 py-1.5 text-xs leading-5 text-muted-foreground">
                  {msg(
                    'managedAgents.agents.modelEffort.hint',
                    'How much the model thinks before replying. Lower effort uses fewer tokens.',
                  )}
                </p>
                {status === 'unknown' ? (
                  <p className="px-2 pb-1.5 text-xs leading-5 text-muted-foreground">
                    {msg(
                      'managedAgents.agents.modelEffort.unverifiedHint',
                      'Not verified in capability catalog; will be passed through to upstream',
                    )}
                  </p>
                ) : null}
                {conflict ? (
                  <p role="alert" className="px-2 pb-1.5 text-xs leading-5 text-destructive">
                    {msg(
                      'managedAgents.agents.modelEffort.unsupportedHint',
                      'Current thinking effort is not supported by this model. Choose a supported level or Default.',
                    )}
                  </p>
                ) : null}
                <ModelEffortChoice
                  value="default"
                  label={msg('managedAgents.agents.modelEffort.default', 'Default')}
                  selected={!effort}
                  onSelect={() => onChange(null)}
                />
                {levels.map((level) => {
                  const unsupported = conflict && effort === level;
                  return (
                    <ModelEffortChoice
                      key={level}
                      value={level}
                      label={effortValueText(msg, level, unsupported)}
                      selected={effort === level}
                      unsupported={unsupported}
                      onSelect={() => onChange(level)}
                    />
                  );
                })}
              </RadioGroup>
            </div>,
            document.body,
          )
        : null}
    </div>
  );
}

type EffortFlyoutPlace = { top: number; left: number; width: number; maxHeight: number; side: 'left' | 'right' };

function effortFlyoutPlace(
  anchor: DOMRect,
  viewportWidth: number,
  viewportHeight: number,
  measuredHeight?: number,
): EffortFlyoutPlace {
  const margin = 8;
  const gap = 8;
  const maxHeight = Math.max(0, viewportHeight - margin * 2);
  const height = Math.min(measuredHeight && measuredHeight > 0 ? measuredHeight : 360, maxHeight);
  const width = Math.min(240, Math.max(0, viewportWidth - margin * 2));
  const spaceRight = viewportWidth - anchor.right - gap;
  const spaceLeft = anchor.left - gap;
  const side = spaceRight >= width || (spaceLeft < width && spaceRight >= spaceLeft) ? 'right' : 'left';
  const preferred = side === 'right' ? anchor.right + gap : anchor.left - gap - width;
  const maxLeft = Math.max(margin, viewportWidth - margin - width);
  const left = Math.min(Math.max(margin, preferred), maxLeft);
  const maxTop = Math.max(margin, viewportHeight - margin - height);
  const top = Math.min(Math.max(margin, anchor.top), maxTop);
  return { top, left, width, maxHeight, side };
}

function effortRadio(flyout: HTMLElement | null): HTMLElement | null {
  if (!flyout) return null;
  return (
    flyout.querySelector<HTMLElement>('[role="radio"][data-checked]') ??
    flyout.querySelector<HTMLElement>('[role="radio"]')
  );
}

function eventTargetsEffortFlyout(event: Event) {
  const nodes: Array<EventTarget | null> = [event.target];
  if ('relatedTarget' in event && event.relatedTarget instanceof EventTarget) {
    nodes.push(event.relatedTarget);
  }
  return nodes.some((node) => node instanceof Element && node.closest('[data-model-effort-flyout]'));
}

function effortValueText(msg: ReturnType<typeof useI18n>['msg'], level: AgentEffortLevel, unsupported: boolean) {
  const label = modelEffortLabel(msg, level);
  if (!unsupported) {
    return label;
  }
  return `${label} (${msg('managedAgents.agents.modelEffort.unsupportedBadge', 'Unsupported')})`;
}

function effortSummaryText(
  msg: ReturnType<typeof useI18n>['msg'],
  effort: AgentEffortLevel | undefined,
  conflict: boolean,
) {
  if (!effort) {
    return '';
  }
  return msg('managedAgents.agents.modelEffort.current', 'Thinking effort: {level}', {
    level: effortValueText(msg, effort, conflict),
  });
}

function ModelEffortChoice({
  value,
  label,
  selected,
  unsupported = false,
  onSelect,
}: {
  value: string;
  label: string;
  selected: boolean;
  unsupported?: boolean;
  onSelect: () => void;
}) {
  return (
    <RadioGroupItem
      value={value}
      onPointerDown={(event) => {
        if (event.button !== 0) {
          return;
        }
        onSelect();
      }}
      className={cn(
        'aspect-auto h-8 w-full items-center justify-start gap-2 rounded-md border-transparent bg-transparent px-2 text-left text-sm font-normal shadow-none after:hidden hover:bg-accent focus-visible:outline-foreground data-checked:border-transparent data-checked:bg-transparent data-checked:shadow-none dark:bg-transparent dark:data-checked:bg-transparent',
        unsupported ? 'text-destructive data-checked:text-destructive' : 'text-foreground data-checked:text-foreground',
      )}
    >
      <Check className={cn('size-4', selected ? 'opacity-100' : 'opacity-0')} aria-hidden />
      <span>{label}</span>
    </RadioGroupItem>
  );
}

function SelectedPills({
  items,
  onRemove,
}: {
  items: Array<{ id: string; label: string }>;
  onRemove: (id: string) => void;
}) {
  const { msg } = useI18n();
  if (!items.length) {
    return null;
  }
  return (
    <div className="mb-2 flex flex-wrap gap-2">
      {items.map((item) => (
        <Badge key={item.id} variant="secondary" className="gap-1.5 py-1 pl-2.5 pr-1">
          <span className="max-w-64 truncate">{item.label}</span>
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            className="size-5 rounded-full"
            aria-label={msg('managedAgents.agents.createDialog.removeItem', 'Remove {name}', { name: item.label })}
            onClick={() => onRemove(item.id)}
          >
            <X className="size-3" aria-hidden />
          </Button>
        </Badge>
      ))}
    </div>
  );
}

function skillCreateHref(workspaceId: string) {
  return `/workspaces/${encodeURIComponent(workspaceId || 'default')}/skills/new`;
}

function mcpServerCreateHref(workspaceId: string) {
  return `/workspaces/${encodeURIComponent(workspaceId || 'default')}/mcp-servers/new`;
}

function openInNewTab(path: string) {
  window.open(path, '_blank', 'noopener,noreferrer');
}

function renderedEditorPresentation(compact: boolean) {
  return compact
    ? {
        container: 'flex flex-col',
        generalFields: '[&_input]:h-9 [&_input]:bg-secondary [&_textarea]:bg-secondary',
        description: 'min-h-[60px] resize-y',
        system: 'min-h-20 resize-y',
        separator: 'hidden',
        toolsOrder: 'order-1',
        skillsOrder: 'order-2',
        multiagentOrder: 'order-3',
      }
    : {
        container: 'space-y-0',
        generalFields: '',
        description: 'min-h-20 resize-y',
        system: 'min-h-28 resize-y',
        separator: undefined,
        toolsOrder: undefined,
        skillsOrder: undefined,
        multiagentOrder: undefined,
      };
}

function selectedConfigurationSummary(count: number, msg: ReturnType<typeof useI18n>['msg']) {
  return count ? String(count) : msg('common.none', 'None');
}

function toolConfigurationSummary(draft: CreateAgentInput, msg: ReturnType<typeof useI18n>['msg']) {
  if (draft.tools.length === 1 && draft.tools[0].type === 'agent_toolset_20260401')
    return msg('managedAgents.agents.detail.builtInTools', 'Built-in tools');
  return draft.tools.length
    ? msg('managedAgents.agents.createDialog.configuredTools', '{count} toolsets', { count: draft.tools.length })
    : msg('common.none', 'None');
}
