import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Check,
  ChevronDown,
  Copy,
  Eraser,
  LoaderCircle,
  Maximize2,
  Minimize2,
  PanelRightClose,
  Play,
  Power,
  RotateCw,
  SquareTerminal,
} from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { copyText } from '../../../shared/lib/clipboard';
import { Badge } from '../../../shared/ui/badge';
import { Button } from '../../../shared/ui/button';
import { ButtonGroup } from '../../../shared/ui/button-group';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import {
  ResizableHandle,
  ResizablePanel,
  ResizablePanelGroup,
  type ResizablePanelHandle,
} from '../../../shared/ui/resizable';
import { Sheet, SheetContent, SheetDescription, SheetTitle } from '../../../shared/ui/sheet';
import { useEnvironmentOptions, type TerminalSessionMode } from './data';
import {
  initialTerminalInfo,
  type TerminalPhase,
  type TerminalSessionInfo,
  type TerminalState,
  type TerminalTemplateSource,
} from './terminal';
import type { TerminalActionsHandle } from './terminal-view';

const EnvironmentTerminalView = lazy(() => import('./terminal-view'));

const stateMessages: Record<TerminalState, [string, string]> = {
  connecting: ['environmentTerminal.connecting', 'Connecting'],
  preparing: ['environmentTerminal.preparing', 'Preparing'],
  open: ['environmentTerminal.open', 'Ready'],
  closed: ['environmentTerminal.closed', 'Disconnected'],
};

const phaseMessages: Record<TerminalPhase, [string, string]> = {
  connecting: ['environmentTerminal.phase.connecting', 'Connecting to server...'],
  creating: ['environmentTerminal.phase.creating', 'Creating sandbox...'],
  configuring: ['environmentTerminal.phase.configuring', 'Configuring environment...'],
  installing: ['environmentTerminal.phase.installing', 'Installing runtimes & packages...'],
  opening: ['environmentTerminal.phase.opening', 'Starting shell...'],
  ready: ['environmentTerminal.open', 'Ready'],
};

const templateSourceMessages: Record<Exclude<TerminalTemplateSource, ''>, [string, string]> = {
  current: ['environmentTerminal.source.current', 'Latest build'],
  previous: ['environmentTerminal.source.previous', 'Previous build'],
  default: ['environmentTerminal.source.default', 'Default image'],
};

const stateDotClasses: Record<TerminalState, string> = {
  connecting: 'bg-[var(--amber-9)]',
  preparing: 'bg-[var(--amber-9)]',
  open: 'bg-[var(--green-9)]',
  closed: 'bg-muted-foreground',
};

export function EnvironmentTerminalTrigger({
  workspaceId,
  available,
  preferLive,
  running,
  onResume,
  onOpen,
  onStop,
}: {
  workspaceId: string;
  available: boolean;
  preferLive: boolean;
  running: boolean;
  onResume: () => void;
  onOpen: (mode: TerminalSessionMode, fresh: boolean) => void;
  onStop: () => void;
}) {
  const { msg } = useI18n();
  const enabled = useEnvironmentOptions(workspaceId).data?.terminal_enabled === true;
  if (!enabled || !available) return null;
  const primaryMode: TerminalSessionMode = preferLive ? 'live' : 'template';
  const primaryLabel = running
    ? msg('environmentTerminal.resume', 'Resume terminal')
    : preferLive
      ? msg('environmentTerminal.tryDebug', 'Try & debug')
      : msg('environmentTerminal.title', 'Terminal');
  const handlePrimary = () => {
    if (running) {
      onResume();
      return;
    }
    onOpen(primaryMode, false);
  };
  return (
    <ButtonGroup>
      <Button type="button" variant="outline" size="sm" onClick={handlePrimary}>
        {running ? (
          <span className="size-2 rounded-full bg-[var(--green-9)]" aria-hidden />
        ) : preferLive ? (
          <Play className="size-3.5" strokeWidth={1.5} />
        ) : (
          <SquareTerminal className="size-3.5" strokeWidth={1.5} />
        )}
        {primaryLabel}
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger
          render={
            <Button
              type="button"
              variant="outline"
              size="icon-sm"
              aria-label={msg('environmentTerminal.modes', 'Terminal modes')}
            />
          }
        >
          <ChevronDown className="size-3.5" strokeWidth={1.5} />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" className="w-72">
          {running ? (
            <>
              <DropdownMenuItem onClick={onResume} className="items-start gap-2.5 py-2">
                <SquareTerminal className="mt-0.5 size-4 shrink-0 text-[var(--green-11)]" strokeWidth={1.5} />
                <div className="min-w-0">
                  <div className="font-medium leading-5">
                    {msg('environmentTerminal.resumeAction', 'Resume running sandbox')}
                  </div>
                  <div className="text-xs leading-4 text-muted-foreground">
                    {msg(
                      'environmentTerminal.resumeDescription',
                      'Reconnect immediately without reinstalling runtimes or packages.',
                    )}
                  </div>
                </div>
              </DropdownMenuItem>
              <DropdownMenuSeparator />
            </>
          ) : null}
          <DropdownMenuItem onClick={() => onOpen('live', true)} className="items-start gap-2.5 py-2">
            <Play className="mt-0.5 size-4 shrink-0" strokeWidth={1.5} />
            <div className="min-w-0">
              <div className="font-medium leading-5">
                {msg('environmentTerminal.modeLiveAction', 'Try current config live')}
              </div>
              <div className="text-xs leading-4 text-muted-foreground">
                {msg(
                  'environmentTerminal.modeLiveDescription',
                  'Run draft runtimes, packages, and init script in a temporary sandbox.',
                )}
              </div>
            </div>
          </DropdownMenuItem>
          <DropdownMenuItem onClick={() => onOpen('template', true)} className="items-start gap-2.5 py-2">
            <SquareTerminal className="mt-0.5 size-4 shrink-0" strokeWidth={1.5} />
            <div className="min-w-0">
              <div className="font-medium leading-5">
                {msg('environmentTerminal.modeTemplateAction', 'Open built template')}
              </div>
              <div className="text-xs leading-4 text-muted-foreground">
                {msg(
                  'environmentTerminal.modeTemplateDescription',
                  'Connect directly to the active template used by real sessions.',
                )}
              </div>
            </div>
          </DropdownMenuItem>
          {running ? (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuItem variant="destructive" onClick={onStop} className="items-start gap-2.5 py-2">
                <Power className="mt-0.5 size-4 shrink-0" strokeWidth={1.5} />
                <div className="min-w-0">
                  <div className="font-medium leading-5">
                    {msg('environmentTerminal.stopAction', 'Stop & destroy sandbox')}
                  </div>
                  <div className="text-xs leading-4 text-muted-foreground">
                    {msg(
                      'environmentTerminal.stopDescription',
                      'Terminate the active debug sandbox immediately and release its quota.',
                    )}
                  </div>
                </div>
              </DropdownMenuItem>
            </>
          ) : null}
        </DropdownMenuContent>
      </DropdownMenu>
    </ButtonGroup>
  );
}

export function EnvironmentTerminalDrawer({
  mounted,
  visible,
  mode,
  fresh,
  runId,
  workspaceId,
  environmentId,
  environmentName,
  draftConfig,
  hasUnsavedChanges,
  draftChangedSinceStart,
  onMinimize,
  onRerun,
  onStop,
}: {
  mounted: boolean;
  visible: boolean;
  mode: TerminalSessionMode;
  fresh: boolean;
  runId: number;
  workspaceId: string;
  environmentId: string;
  environmentName?: string;
  draftConfig?: Record<string, unknown>;
  hasUnsavedChanges?: boolean;
  draftChangedSinceStart?: boolean;
  onMinimize: () => void;
  onRerun: (nextMode: TerminalSessionMode) => void;
  onStop: () => void;
}) {
  const { msg } = useI18n();
  const [state, setState] = useState<TerminalState>('connecting');
  const [expanded, setExpanded] = useState(false);
  const [session, setSession] = useState<TerminalSessionInfo>(() => initialTerminalInfo(mode));
  const [hasOutput, setHasOutput] = useState(false);
  const [promptDelayed, setPromptDelayed] = useState(false);
  const panel = useRef<ResizablePanelHandle>(null);
  const actionsRef = useRef<TerminalActionsHandle | null>(null);
  const notices = useMemo(
    () => ({
      failed: msg('environmentTerminal.failed', 'Could not open the terminal. Check the server logs or try again.'),
      closed: msg('environmentTerminal.lost', 'Connection lost.'),
    }),
    [msg],
  );
  useEffect(() => {
    setState('connecting');
    setSession(initialTerminalInfo(mode));
    setHasOutput(false);
    setPromptDelayed(false);
  }, [runId, mode]);
  const handleOutput = useCallback(() => {
    setHasOutput(true);
    setPromptDelayed(false);
  }, []);
  useEffect(() => {
    if (state !== 'open' || hasOutput) {
      setPromptDelayed(false);
      return;
    }
    const timer = window.setTimeout(() => setPromptDelayed(true), 2000);
    return () => window.clearTimeout(timer);
  }, [state, hasOutput]);
  const toggleWidth = () => {
    const next = !expanded;
    setExpanded(next);
    panel.current?.resize(next ? '100%' : '46%');
  };
  const showOverlay =
    state === 'connecting' ||
    (state === 'preparing' &&
      (session.mode !== 'live' || session.phase === 'connecting' || session.phase === 'creating'));
  const showConfigStale =
    state !== 'closed' && session.mode === 'live' && Boolean(draftChangedSinceStart || session.configChanged);
  return (
    <Sheet
      open={mounted}
      modal={false}
      onOpenChange={(next, details) => {
        if (!next && details.reason === 'escape-key' && visible) {
          onMinimize();
          return;
        }
        if (!next) return;
      }}
    >
      <SheetContent
        side="right"
        showOverlay={false}
        showCloseButton={false}
        className={`environment-terminal-sheet pointer-events-none gap-0 border-0 bg-transparent p-0 shadow-none ring-0 sm:max-w-none ${visible ? '' : 'hidden'}`}
      >
        <ResizablePanelGroup orientation="horizontal" className="pointer-events-none min-h-0 flex-1">
          <ResizablePanel minSize={0} />
          <ResizableHandle
            aria-label={msg('environmentTerminal.resize', 'Resize terminal')}
            className="pointer-events-auto w-1.5 bg-transparent after:bg-transparent hover:after:bg-border"
            onDoubleClick={toggleWidth}
          />
          <ResizablePanel
            panelRef={panel}
            defaultSize="46%"
            minSize="340px"
            maxSize="100%"
            className="dark environment-terminal-panel pointer-events-auto flex flex-col overflow-hidden rounded-[var(--console-panel-radius,12px)] border-[0.5px] border-border bg-[var(--sand-1)] text-foreground shadow-[var(--shadow-popover)]"
          >
            <TerminalHeaderBar
              environmentId={environmentId}
              environmentName={environmentName}
              hasUnsavedChanges={hasUnsavedChanges}
              state={state}
              session={session}
              expanded={expanded}
              promptDelayed={promptDelayed}
              showConfigStale={showConfigStale}
              onClear={() => {
                actionsRef.current?.clear();
                actionsRef.current?.focus();
              }}
              onRerun={() => onRerun(mode)}
              onToggleWidth={toggleWidth}
              onMinimize={onMinimize}
              onStop={onStop}
            />
            <div className="relative min-h-0 flex-1 bg-[var(--sand-1)]">
              <Suspense fallback={null}>
                <EnvironmentTerminalView
                  key={`${runId}-${mode}`}
                  workspaceId={workspaceId}
                  environmentId={environmentId}
                  mode={mode}
                  fresh={fresh}
                  visible={visible}
                  draftConfig={mode === 'live' ? draftConfig : undefined}
                  notices={notices}
                  actionsRef={actionsRef}
                  onStateChange={setState}
                  onSessionChange={setSession}
                  onOutput={handleOutput}
                />
              </Suspense>
              {showOverlay ? <TerminalPreparingOverlay session={session} /> : null}
            </div>
          </ResizablePanel>
        </ResizablePanelGroup>
      </SheetContent>
    </Sheet>
  );
}

function TerminalHeaderBar({
  environmentId,
  environmentName,
  hasUnsavedChanges,
  state,
  session,
  expanded,
  promptDelayed,
  showConfigStale,
  onClear,
  onRerun,
  onToggleWidth,
  onMinimize,
  onStop,
}: {
  environmentId: string;
  environmentName?: string;
  hasUnsavedChanges?: boolean;
  state: TerminalState;
  session: TerminalSessionInfo;
  expanded: boolean;
  promptDelayed: boolean;
  showConfigStale: boolean;
  onClear: () => void;
  onRerun: () => void;
  onToggleWidth: () => void;
  onMinimize: () => void;
  onStop: () => void;
}) {
  const { msg } = useI18n();
  const [stateId, stateFallback] = stateMessages[state];
  const sourceLabel =
    session.mode !== 'live' && session.templateSource ? templateSourceMessages[session.templateSource] : null;
  const showSavedConfig = session.mode === 'template' && Boolean(hasUnsavedChanges);
  const showMeta = Boolean(sourceLabel || showSavedConfig || session.sandboxId || promptDelayed);
  return (
    <div className="shrink-0 border-b-[0.5px] border-border bg-[var(--sand-2)] text-xs">
      <div className="flex h-10 items-center gap-2 px-3">
        <SquareTerminal className="size-3.5 shrink-0 text-muted-foreground" strokeWidth={1.5} aria-hidden />
        <SheetTitle className="min-w-0 truncate text-xs font-medium text-foreground">
          {environmentName || msg('environmentTerminal.title', 'Terminal')}
        </SheetTitle>
        <SheetDescription className="sr-only">{environmentId}</SheetDescription>
        <Badge variant="secondary" className="shrink-0 rounded-md font-normal text-foreground">
          {session.mode === 'live'
            ? msg('environmentTerminal.modeLiveBadge', 'Live trial')
            : msg('environmentTerminal.modeTemplateBadge', 'Built template')}
        </Badge>
        <span role="status" className="inline-flex shrink-0 items-center gap-1.5 text-muted-foreground">
          <span className={`size-1.5 rounded-full ${stateDotClasses[state]}`} aria-hidden />
          {msg(stateId, stateFallback)}
        </span>
        <TerminalHeaderActions
          state={state}
          mode={session.mode}
          expanded={expanded}
          onClear={onClear}
          onRerun={onRerun}
          onToggleWidth={onToggleWidth}
          onMinimize={onMinimize}
          onStop={onStop}
        />
      </div>
      {showMeta ? (
        <TerminalMetaBar
          sourceLabel={sourceLabel}
          showSavedConfig={showSavedConfig}
          promptDelayed={promptDelayed}
          sandboxId={session.sandboxId}
        />
      ) : null}
      {showConfigStale ? <TerminalStaleConfigBar onRerun={onRerun} /> : null}
    </div>
  );
}

function TerminalHeaderActions({
  state,
  mode,
  expanded,
  onClear,
  onRerun,
  onToggleWidth,
  onMinimize,
  onStop,
}: {
  state: TerminalState;
  mode: TerminalSessionMode;
  expanded: boolean;
  onClear: () => void;
  onRerun: () => void;
  onToggleWidth: () => void;
  onMinimize: () => void;
  onStop: () => void;
}) {
  const { msg } = useI18n();
  return (
    <div className="ml-auto flex shrink-0 items-center gap-1">
      {state === 'open' ? (
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          aria-label={msg('environmentTerminal.clear', 'Clear terminal')}
          title={msg('environmentTerminal.clear', 'Clear terminal')}
          onClick={onClear}
        >
          <Eraser className="size-3.5" strokeWidth={1.5} />
        </Button>
      ) : null}
      {state === 'closed' || mode === 'live' ? (
        <Button type="button" variant="outline" size="xs" onClick={onRerun}>
          <RotateCw className="size-3" strokeWidth={1.5} />
          {mode === 'live'
            ? msg('environmentTerminal.rerun', 'Rerun')
            : msg('environmentTerminal.reconnect', 'Reconnect')}
        </Button>
      ) : null}
      <Button
        type="button"
        variant="ghost"
        size="icon-xs"
        aria-label={
          expanded
            ? msg('environmentTerminal.restore', 'Restore terminal size')
            : msg('environmentTerminal.maximize', 'Maximize terminal')
        }
        title={
          expanded
            ? msg('environmentTerminal.restore', 'Restore terminal size')
            : msg('environmentTerminal.maximize', 'Maximize terminal')
        }
        onClick={onToggleWidth}
      >
        {expanded ? (
          <Minimize2 className="size-3.5" strokeWidth={1.5} />
        ) : (
          <Maximize2 className="size-3.5" strokeWidth={1.5} />
        )}
      </Button>
      {state !== 'closed' ? (
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          aria-label={msg('environmentTerminal.minimize', 'Hide panel and keep sandbox running')}
          title={msg('environmentTerminal.minimize', 'Hide panel and keep sandbox running')}
          onClick={onMinimize}
        >
          <PanelRightClose className="size-3.5" strokeWidth={1.5} />
        </Button>
      ) : null}
      <Button
        type="button"
        variant="ghost"
        size="icon-xs"
        className="hover:text-destructive"
        aria-label={msg('environmentTerminal.closeDestroy', 'Close terminal and stop sandbox')}
        title={msg('environmentTerminal.closeDestroy', 'Close terminal and stop sandbox')}
        onClick={onStop}
      >
        <Power className="size-3.5" strokeWidth={1.5} />
      </Button>
    </div>
  );
}

function TerminalStaleConfigBar({ onRerun }: { onRerun: () => void }) {
  const { msg } = useI18n();
  return (
    <div className="flex items-center justify-between gap-2 border-t-[0.5px] border-border/70 bg-[var(--amber-a2)] px-3 py-1.5 text-xs text-[var(--amber-11)]">
      <span className="min-w-0 truncate">
        {msg('environmentTerminal.configStaleHint', 'Configuration changed since this sandbox started.')}
      </span>
      <Button type="button" variant="outline" size="xs" onClick={onRerun}>
        {msg('environmentTerminal.rerunWithChanges', 'Rerun with changes')}
      </Button>
    </div>
  );
}

function TerminalMetaBar({
  sourceLabel,
  showSavedConfig,
  promptDelayed,
  sandboxId,
}: {
  sourceLabel: [string, string] | null;
  showSavedConfig: boolean;
  promptDelayed: boolean;
  sandboxId: string;
}) {
  const { msg } = useI18n();
  const [copied, setCopied] = useState(false);
  const copySandboxId = async () => {
    if (!sandboxId) return;
    await copyText(sandboxId);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 900);
  };
  return (
    <div className="flex h-7 items-center gap-2 border-t-[0.5px] border-border/70 px-3 text-xs text-muted-foreground">
      {sourceLabel ? (
        <Badge variant="secondary" className="shrink-0 rounded-md font-normal text-muted-foreground">
          {msg(sourceLabel[0], sourceLabel[1])}
        </Badge>
      ) : null}
      {showSavedConfig ? (
        <Badge variant="outline" className="shrink-0 rounded-md font-normal text-muted-foreground">
          {msg('environmentTerminal.savedConfigBadge', 'Saved config')}
        </Badge>
      ) : null}
      {promptDelayed ? (
        <span className="min-w-0 truncate">
          {msg('environmentTerminal.pressEnterHint', 'Press Enter if no prompt appears')}
        </span>
      ) : null}
      {sandboxId ? (
        <Button
          type="button"
          variant="ghost"
          size="xs"
          className="ml-auto shrink-0 font-mono text-muted-foreground"
          aria-label={msg('common.copyValue', 'Copy {value}', { value: sandboxId })}
          onClick={() => void copySandboxId()}
        >
          <span>{sandboxId.slice(0, 12)}</span>
          {copied ? <Check className="size-3" aria-hidden /> : <Copy className="size-3" aria-hidden />}
        </Button>
      ) : null}
    </div>
  );
}

function TerminalPreparingOverlay({ session }: { session: TerminalSessionInfo }) {
  const { msg } = useI18n();
  const [phaseId, phaseFallback] = phaseMessages[session.phase] ?? phaseMessages.connecting;
  return (
    <div className="pointer-events-none absolute inset-0 flex items-center justify-center bg-[var(--sand-1)] p-6">
      <div className="flex flex-col items-center gap-2 text-center">
        <div className="flex items-center gap-2 text-sm text-foreground">
          <LoaderCircle className="size-4 animate-spin motion-reduce:animate-none" strokeWidth={1.5} aria-hidden />
          <span>{msg(phaseId, phaseFallback)}</span>
        </div>
        {session.template ? <p className="font-mono text-xs text-muted-foreground">{session.template}</p> : null}
      </div>
    </div>
  );
}
