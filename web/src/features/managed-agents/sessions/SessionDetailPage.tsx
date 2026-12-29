import { budgetErrorMessage } from '../resources/budget-errors';
import { useSessionBudgetSync } from './useSessionBudgetSync';
import { FollowSentSessionMessage } from './FollowSentSessionMessage';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation } from '@tanstack/react-router';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { toast } from '../../../shared/ui/sonner';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '../../../shared/ui/tooltip';
import {
  MessageScroller,
  MessageScrollerButton,
  MessageScrollerContent,
  MessageScrollerProvider,
  MessageScrollerViewport,
} from '../../../shared/ui/message-scroller';
import { useWorkspace } from '../../../shared/workspaces/context';
import {
  addSessionFileResource,
  archiveManagedEntity,
  deleteManagedEntity,
  listAllSessionThreads,
  postSessionToolConfirmation,
  refreshAllSessionThreads,
  retrieveSessionDetailSession,
  SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS,
  updateSessionBudget,
  sessionThreadListSignature,
} from '../api';
import { ManagedDetailBreadcrumb } from '../components/breadcrumbs';
import { ResourceIdButton } from '../components/ResourceIdButton';
import { ResourceNotFound, useResourceMissingCopy } from '../components/resource-not-found';
import { ConfirmEntityDialog, ManagedErrorAlert, ManagedWarningAlert } from '../components/common';
import { resourceTitle } from '../labels';
import { budgetWireBody, parseBudgetUsdInput, type SessionBudgetState } from '../resources/budget';
import { SessionBudgetBanner } from './SessionBudgetBanner';
import {
  type EventsTabProps,
  type QuickstartSessionEvent,
  type ResourceConfig,
  type SessionApiResponse,
  type SessionEventListEntry,
  type SessionFileResourceFormValue,
  type SessionThreadApiResponse,
  type SessionToolConfirmationInput,
  type ToolCallEntry,
} from '../types';
import { channelSessionsBackHref } from './sessionReturn';
import { copyText, errorMessage, managedEntityListHref } from '../utils';
import { Archive, ArrowDown, ChevronDown, Copy, PanelRightOpen, RotateCcw, X } from 'lucide-react';
import {
  type Dispatch,
  type KeyboardEvent as ReactKeyboardEvent,
  type SetStateAction,
  useCallback,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { SessionDetailDeltaFramesContext, useDocumentVisible, useSessionDetailEventData } from './sessionDetailData';
import { useSessionTitleSync } from './useSessionTitleSync';
import {
  buildSessionDetailLaneState,
  buildSessionDetailSummary,
  buildSessionEventsByLane,
  buildSessionTimeline,
  buildSessionTimelineVisibleIds,
  findActiveAwaitingToolCall,
  flattenSessionEntriesByLane,
  nearestSessionEventEntry,
  readSessionArchivedLanePreference,
  readSessionDetailInitialEventId,
  readSessionDetailInitialLaneId,
  resolveSelectedSessionEventEntry,
  scrollSessionEntryIntoView,
  sessionDetailEventCopyPayload,
  sessionEventEntrySelectionId,
  sessionEventEntryRowId,
  sessionEventThreadId,
  sessionEventUpdateTimestamp,
  sessionShouldStreamEvents,
  sessionStatusIsLive,
  sessionStatusFromEventType,
  writeSessionArchivedLanePreference,
  writeSessionDetailUrlState,
} from './sessionDetailModel';
import {
  EventsMinimap,
  EventsMinimapSkeleton,
  LaneTabStrip,
  scrollSessionEntryToOffset,
  SESSION_MAIN_LANE_ID,
  sessionTimelineNow,
} from './sessionTimeline';
import {
  buildSessionEventEntries,
  hasWallClockMs,
  sessionEventKey,
  sessionEventTimestamp,
  sessionEventType,
  latestRequiresActionEventIDs,
  latestOpenModelRequest,
  sessionIsToolResultEvent,
  sessionStatusFromEvents,
} from './sessionTraceModel';
import { SessionTraceEmpty, SessionTraceSearch, SessionTraceSkeleton } from './SessionTracePanel';
import { SessionInspector } from './SessionInspector';
import {
  readSessionInspectorTab,
  type SessionInspectorTab,
  writeSessionInspectorUrlState,
} from './sessionInspectorModel';
import { SessionHeaderSummary } from './SessionHeaderSummary';
import { latestSessionIdlePresentationState } from './sessionExecutionState';
import { buildSessionEntriesByLane } from './sessionLaneEntries';
import { useSessionContext } from './useSessionContext';
import { SessionMessageComposer } from './SessionMessageComposer';
import { SessionStartState } from './SessionStartState';
import { SessionOutputFiles } from './SessionOutputFiles';
import { sessionFilesQueryKey } from './sessionFiles';
import { useSessionResourceRefresh } from './useSessionResourceRefresh';
import { SessionRequiresActionCard } from './SessionRequiresActionCard';
import { SessionTranscriptView } from './SessionTranscriptView';
import { SessionTraceWorkspaceLayout } from './SessionTraceWorkspaceLayout';
import { sessionTraceKeyboardTarget } from './sessionTraceInteractions';

const SESSION_CHROME_GUTTER_CLASS_NAME = 'px-4 @min-[640px]:px-6 @min-[1024px]:px-8';

function sessionPendingAction(
  toolCall: ToolCallEntry | null,
  onConfirm: (input: SessionToolConfirmationInput) => Promise<void>,
  disabled: boolean,
  threadNameById: Map<string, string>,
  mainLabel: string,
) {
  if (!toolCall) return undefined;
  const threadId = sessionEventThreadId(toolCall.event);
  return (
    <SessionRequiresActionCard
      toolCall={toolCall}
      onConfirm={onConfirm}
      disabled={disabled}
      threadLabel={threadNameById.get(threadId) ?? (threadId === SESSION_MAIN_LANE_ID ? mainLabel : threadId)}
    />
  );
}

interface BudgetChangeDeps {
  workspaceId: string;
  onUpdated: (next: SessionApiResponse) => void;
  onError: (message: string | null) => void;
  onBusyChange: (busy: boolean) => void;
  toastFor: (cents: number | null) => string;
}

async function applyBudgetChange(
  session: SessionApiResponse,
  usd: string | null,
  deps: BudgetChangeDeps,
): Promise<void> {
  const parsed = usd === null ? { ok: true as const, cents: null } : parseBudgetUsdInput(usd);
  if (!parsed.ok) return;
  deps.onBusyChange(true);
  deps.onError(null);
  try {
    deps.onUpdated(
      await updateSessionBudget(
        session.id,
        parsed.cents === null ? null : budgetWireBody(parsed.cents),
        deps.workspaceId,
      ),
    );
    toast.success(deps.toastFor(parsed.cents));
  } catch (error) {
    deps.onError(errorMessage(error));
  } finally {
    deps.onBusyChange(false);
  }
}

function budgetToastMessage(cents: number | null, msg: (key: string, fallback: string) => string): string {
  return cents === null
    ? msg('managedAgents.budget.removedToast', 'Budget removed — you can continue messaging')
    : msg('managedAgents.budget.updatedToast', 'Budget updated — you can continue messaging');
}

function SessionBudgetBannerSection({
  budget,
  archived,
  busy,
  onChangeBudget,
}: {
  budget: SessionBudgetState | null;
  archived: boolean;
  busy: boolean;
  onChangeBudget: (usd: string | null) => Promise<void>;
}) {
  if (!budget || archived) return null;
  return <SessionBudgetBanner state={budget} busy={busy} onChangeBudget={onChangeBudget} />;
}

function sessionDetailChrome({
  workspaceId,
  search,
  sessionsHref,
  sessionsLabel,
  channelLabel,
  sessionsBackLabel,
}: {
  workspaceId: string;
  search: string;
  sessionsHref: string;
  sessionsLabel: string;
  channelLabel: string;
  sessionsBackLabel: string;
}) {
  const channelBackHref = channelSessionsBackHref(search, workspaceId);
  if (!channelBackHref) {
    return { listHref: sessionsHref, listLabel: sessionsLabel, backLabel: sessionsBackLabel };
  }
  return { listHref: channelBackHref, listLabel: channelLabel, backLabel: channelLabel };
}

function SessionNotFound({
  sessionId,
  listHref,
  backLabel,
  loadError,
}: {
  sessionId: string;
  listHref: string;
  backLabel: string;
  loadError: string | null;
}) {
  const copy = useResourceMissingCopy(loadError, 'session', sessionId);
  return <ResourceNotFound title={copy.title} sentence={copy.sentence} backHref={listHref} backLabel={backLabel} />;
}

function syncSessionThreadsList(
  sessionId: string,
  workspaceId: string,
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>,
  isActive: () => boolean,
  onError: (message: string | null) => void,
  fresh = false,
  onSettled?: (succeeded: boolean) => void,
) {
  const load = fresh
    ? refreshAllSessionThreads(sessionId, workspaceId, isActive)
    : listAllSessionThreads(sessionId, workspaceId);
  void load
    .then((threadsPage) => {
      if (!threadsPage || !isActive()) {
        return;
      }
      onError(null);
      const nextThreads = threadsPage.data ?? [];
      setThreads((currentThreads) =>
        sessionThreadListSignature(currentThreads) === sessionThreadListSignature(nextThreads)
          ? currentThreads
          : nextThreads,
      );
      onSettled?.(true);
    })
    .catch((error: unknown) => {
      if (isActive()) {
        onError(errorMessage(error));
        onSettled?.(false);
      }
    });
}

function findThreadHistoryDisagreements(
  events: QuickstartSessionEvent[],
  threads: SessionThreadApiResponse[],
  handled: ReadonlySet<string>,
  pending: ReadonlySet<string>,
) {
  const knownStatusById = new Map(threads.map((thread) => [thread.id, (thread.status ?? '').toLowerCase()]));
  const latestStatusByThreadId = new Map<string, { status: string; eventId: string }>();
  const disagreements = new Set<string>();
  for (const event of events) {
    const type = sessionEventType(event);
    const threadId = sessionEventThreadId(event);
    if (!threadId || threadId === SESSION_MAIN_LANE_ID) continue;
    if (type === 'session.thread_created' && !knownStatusById.has(threadId)) {
      disagreements.add(`${threadId}:missing`);
    } else if (type.startsWith('session.thread_status_')) {
      const status = sessionStatusFromEventType(type.replace('session.thread_status_', 'session.status_'));
      if (status)
        latestStatusByThreadId.set(threadId, { status: status.toLowerCase(), eventId: sessionEventKey(event) });
    }
  }
  for (const [threadId, { status, eventId }] of latestStatusByThreadId) {
    const knownStatus = knownStatusById.get(threadId);
    if (knownStatus === undefined) disagreements.add(`${threadId}:missing`);
    else if (knownStatus !== status) disagreements.add(`${threadId}:status:${eventId}`);
  }
  return [...disagreements].filter((key) => !handled.has(key) && !pending.has(key));
}

function useTimedSessionThreadRefresh({
  sessionId,
  workspaceId,
  pageVisible,
  setThreads,
  onError,
}: {
  sessionId: string | null;
  workspaceId: string;
  pageVisible: boolean;
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>;
  onError: (message: string | null) => void;
}) {
  const timerRef = useRef<number | null>(null);
  const generationRef = useRef(0);
  const pendingKeysRef = useRef(new Set<string>());
  const handledKeysRef = useRef(new Set<string>());

  const clearTimer = useCallback(() => {
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    pendingKeysRef.current.clear();
  }, []);

  useEffect(() => {
    return () => {
      generationRef.current += 1;
      clearTimer();
    };
  }, [clearTimer, pageVisible, sessionId, workspaceId]);

  const scheduleRefresh = useCallback(
    (keys?: string[]) => {
      if (!sessionId || !pageVisible) {
        return;
      }
      keys?.forEach((key) => pendingKeysRef.current.add(key));
      if (timerRef.current !== null) {
        return;
      }
      const generation = generationRef.current;
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        const batchKeys = [...pendingKeysRef.current];
        syncSessionThreadsList(
          sessionId,
          workspaceId,
          setThreads,
          () => generationRef.current === generation,
          onError,
          true,
          (succeeded) => {
            batchKeys.forEach((key) => {
              if (succeeded) handledKeysRef.current.add(key);
              pendingKeysRef.current.delete(key);
            });
          },
        );
      }, 600);
    },
    [onError, pageVisible, sessionId, setThreads, workspaceId],
  );

  return { clearTimer, handledKeysRef, pendingKeysRef, scheduleRefresh };
}

function useHistoryThreadReconcile({
  metadataLoaded,
  sessionId,
  pageVisible,
  workspaceId,
  refreshKey,
  events,
  threads,
  handledKeysRef,
  pendingKeysRef,
  scheduleRefresh,
}: {
  metadataLoaded: boolean;
  sessionId: string | null;
  pageVisible: boolean;
  workspaceId: string;
  refreshKey: number;
  events: QuickstartSessionEvent[];
  threads: SessionThreadApiResponse[];
  handledKeysRef: { current: Set<string> };
  pendingKeysRef: { current: Set<string> };
  scheduleRefresh: (keys?: string[]) => void;
}) {
  const scopeKey = `${workspaceId}:${sessionId ?? ''}:${refreshKey}`;
  const scopeRef = useRef(scopeKey);
  useEffect(() => {
    if (scopeRef.current !== scopeKey) {
      scopeRef.current = scopeKey;
      handledKeysRef.current.clear();
      pendingKeysRef.current.clear();
    }
    if (!metadataLoaded || !sessionId || !pageVisible) return;
    const disagreements = findThreadHistoryDisagreements(
      events,
      threads,
      handledKeysRef.current,
      pendingKeysRef.current,
    );
    if (!disagreements.length) return;
    scheduleRefresh(disagreements);
  }, [
    events,
    handledKeysRef,
    metadataLoaded,
    pageVisible,
    pendingKeysRef,
    scheduleRefresh,
    scopeKey,
    sessionId,
    threads,
  ]);
}

function useSessionThreadSync({
  session,
  workspaceId,
  pageVisible,
  setThreads,
  onError,
}: {
  session: SessionApiResponse | null;
  workspaceId: string;
  pageVisible: boolean;
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>;
  onError: (message: string | null) => void;
}) {
  const sessionId = session?.id ?? null;
  const live = Boolean(session && !session.archived_at && sessionStatusIsLive(session.status));
  const shouldStreamEvents = useEffectEvent(() => sessionShouldStreamEvents(session));
  const wasVisibleRef = useRef(pageVisible);

  useEffect(() => {
    const wasVisible = wasVisibleRef.current;
    wasVisibleRef.current = pageVisible;
    if (!sessionId || !shouldStreamEvents() || !pageVisible || wasVisible) {
      return;
    }
    let active = true;
    syncSessionThreadsList(sessionId, workspaceId, setThreads, () => active, onError, true);
    return () => {
      active = false;
    };
  }, [onError, pageVisible, sessionId, setThreads, workspaceId]);

  useEffect(() => {
    if (!sessionId || !live || !pageVisible) {
      return;
    }
    let active = true;
    const interval = window.setInterval(
      () => syncSessionThreadsList(sessionId, workspaceId, setThreads, () => active, onError),
      SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS,
    );
    return () => {
      active = false;
      window.clearInterval(interval);
    };
  }, [live, onError, pageVisible, sessionId, setThreads, workspaceId]);
}

export function SessionDetailPage({ config, sessionId }: { config: ResourceConfig; sessionId: string }) {
  const queryClient = useQueryClient();
  const { activeWorkspaceId } = useWorkspace();
  const { msg } = useI18n();
  const formatters = useFormatters();
  const location = useLocation();
  const { listHref, listLabel, backLabel } = sessionDetailChrome({
    workspaceId: activeWorkspaceId,
    search: location.searchStr,
    sessionsHref: managedEntityListHref(activeWorkspaceId, 'sessions'),
    sessionsLabel: resourceTitle(config, msg),
    channelLabel: msg('managedAgents.channels.sessionMgmt', '会话管理'),
    sessionsBackLabel: msg('managedAgents.sessions.detail.backToList', 'Back to sessions'),
  });
  const [session, setSession] = useState<SessionApiResponse | null>(null);
  const [threads, setThreads] = useState<SessionThreadApiResponse[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [metadataError, setMetadataError] = useState<string | null>(null);
  const [mutationError, setMutationError] = useState<string | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const [eventRefreshKey, setEventRefreshKey] = useState(0);
  const [sentMessageVersion, setSentMessageVersion] = useState(0);
  const [summaryClock, setSummaryClock] = useState(Date.now);
  const [query, setQuery] = useState('');
  const [selectedLaneId, setSelectedLaneId] = useState(readSessionDetailInitialLaneId);
  const [showArchivedLanes, setShowArchivedLanesState] = useState(readSessionArchivedLanePreference);
  const [selectedEntryId, setSelectedEntryId] = useState<string | null>(readSessionDetailInitialEventId);
  const [hoveredEventId, setHoveredEventId] = useState<string | null>(null);
  const [inspectorOpen, setInspectorOpen] = useState(true);
  const [inspectorTab, setInspectorTab] = useState<SessionInspectorTab>(readSessionInspectorTab);
  const [confirmAction, setConfirmAction] = useState<'archive' | 'delete' | null>(null);
  const [busyAction, setBusyAction] = useState<string | null>(null);
  const [metadataLoaded, setMetadataLoaded] = useState(false);
  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const suppressScrollSeekUntilRef = useRef(0);
  const pageVisible = useDocumentVisible();
  const activeSessionId = session?.id ?? null;
  const {
    clearTimer: clearThreadRefreshTimer,
    handledKeysRef: handledThreadKeysRef,
    pendingKeysRef: pendingThreadKeysRef,
    scheduleRefresh: refreshSessionThreads,
  } = useTimedSessionThreadRefresh({
    sessionId: activeSessionId,
    workspaceId: activeWorkspaceId,
    pageVisible,
    setThreads,
    onError: setMetadataError,
  });
  const setShowArchivedLanes = (value: boolean) => {
    setShowArchivedLanesState(value);
    writeSessionArchivedLanePreference(value);
  };
  const { refresh: refreshSessionResources, error: resourceRefreshError } = useSessionResourceRefresh(
    session,
    activeWorkspaceId,
    inspectorOpen && inspectorTab === 'resources',
    setSession,
  );
  const handleAddFileResource = useCallback(
    (resource: SessionFileResourceFormValue) =>
      addSessionFileResource(session!.id, resource, activeWorkspaceId).then(refreshSessionResources),
    [activeWorkspaceId, refreshSessionResources, session],
  );
  const handlePrimaryStreamEvent = useCallback(
    (event: QuickstartSessionEvent) => {
      const type = sessionEventType(event);
      const nextStatus = sessionStatusFromEventType(type);
      if (nextStatus) {
        setSession((currentSession) =>
          currentSession && currentSession.id === activeSessionId
            ? {
                ...currentSession,
                status: nextStatus,
                updated_at: sessionEventUpdateTimestamp(event, currentSession.updated_at),
                archived_at:
                  type === 'session.deleted'
                    ? (currentSession.archived_at ?? sessionEventUpdateTimestamp(event, currentSession.updated_at))
                    : currentSession.archived_at,
              }
            : currentSession,
        );
      }
      if (
        type === 'session.thread_created' ||
        type.startsWith('session.thread_status_') ||
        type === 'session.status_idle'
      ) {
        refreshSessionThreads();
      }
      if (sessionIsToolResultEvent(event)) {
        void refreshSessionResources();
        if (activeSessionId)
          void queryClient.invalidateQueries({ queryKey: sessionFilesQueryKey(activeWorkspaceId, activeSessionId) });
      }
    },
    [activeSessionId, activeWorkspaceId, queryClient, refreshSessionResources, refreshSessionThreads],
  );

  useEffect(() => {
    let active = true;
    setLoading(true);
    setSession(null);
    setLoadError(null);
    setMetadataError(null);
    setThreads([]);
    setMetadataLoaded(false);
    void (async () => {
      try {
        const loadedSession = await retrieveSessionDetailSession(sessionId, activeWorkspaceId);
        if (!active) {
          return;
        }
        setSession(loadedSession);
        setLoading(false);

        try {
          const threadsPage = await listAllSessionThreads(loadedSession.id, activeWorkspaceId);
          if (active) {
            setThreads(threadsPage.data ?? []);
          }
        } catch (error) {
          if (active) {
            setMetadataError(errorMessage(error));
          }
        } finally {
          if (active) {
            setMetadataLoaded(true);
          }
        }
      } catch (error) {
        if (active) {
          setSession(null);
          setLoadError(errorMessage(error));
          setLoading(false);
          setMetadataLoaded(true);
        }
      }
    })();
    return () => {
      active = false;
      clearThreadRefreshTimer();
    };
  }, [activeWorkspaceId, clearThreadRefreshTimer, refreshKey, sessionId]);

  useSessionThreadSync({
    session,
    workspaceId: activeWorkspaceId,
    pageVisible,
    setThreads,
    onError: setMetadataError,
  });

  useEffect(() => {
    setSummaryClock(Date.now());
    const interval = window.setInterval(() => setSummaryClock(Date.now()), sessionSummaryRefreshInterval(session));
    return () => window.clearInterval(interval);
  }, [session?.archived_at, session?.id, session?.status]);

  const laneState = useMemo(
    () => buildSessionDetailLaneState(threads, msg, showArchivedLanes),
    [msg, showArchivedLanes, threads],
  );
  const { lanes, threadNameById, laneIdByThreadId, archivedLaneCount, isMultiAgent } = laneState;
  const activeLane = lanes.some((lane) => lane.id === selectedLaneId) ? selectedLaneId : SESSION_MAIN_LANE_ID;
  const eventData = useSessionDetailEventData({
    sessionId: session?.id ?? null,
    workspaceId: activeWorkspaceId,
    threads,
    selectedThreadId: activeLane,
    includeArchivedThreads: showArchivedLanes,
    live: sessionShouldStreamEvents(session),
    onPrimaryEvent: handlePrimaryStreamEvent,
    refreshKey: refreshKey + eventRefreshKey,
  });
  const events = eventData.events;
  useHistoryThreadReconcile({
    metadataLoaded,
    sessionId: activeSessionId,
    pageVisible,
    workspaceId: activeWorkspaceId,
    refreshKey,
    events: eventData.primaryEvents,
    threads,
    handledKeysRef: handledThreadKeysRef,
    pendingKeysRef: pendingThreadKeysRef,
    scheduleRefresh: refreshSessionThreads,
  });
  useSessionTitleSync(session, events, activeWorkspaceId, setSession, sessionId);
  const { budget, budgetReached } = useSessionBudgetSync(session, events, activeWorkspaceId, mutationError, setSession);
  const eventsLoading = eventData.loading || eventData.childLoading;
  const eventError = eventData.error;

  // Reconcile the header status from the event cache, not just live stream frames,
  // so a missed frame (or a reply that fully landed before SSE subscribed) still
  // corrects an optimistic "running". No-op while the statuses agree.
  useEffect(() => {
    const next = sessionStatusFromEvents(events);
    if (!next || !session) {
      return;
    }
    setSession((currentSession) => {
      const currentStatus = currentSession?.status.toLowerCase();
      if (
        !currentSession ||
        currentSession.id !== session.id ||
        ((currentStatus === 'terminated' || currentStatus === 'deleted') && next.status !== 'deleted')
      ) {
        return currentSession;
      }
      // Mirror the live-frame path: a cached session.deleted must also archive,
      // otherwise the header keeps the Archive action enabled.
      const archivedAt =
        next.status === 'deleted'
          ? (currentSession.archived_at ?? sessionEventUpdateTimestamp(next.event, currentSession.updated_at))
          : currentSession.archived_at;
      if (next.status === currentSession.status.toLowerCase() && archivedAt === currentSession.archived_at) {
        return currentSession;
      }
      return { ...currentSession, status: next.status, archived_at: archivedAt };
    });
  }, [events, session]);
  const traceStartMs = useMemo(() => {
    const sessionStart = session?.created_at ? Date.parse(session.created_at) : NaN;
    if (Number.isFinite(sessionStart)) {
      return sessionStart;
    }
    return events.map(sessionEventTimestamp).find(Boolean) ?? 0;
  }, [events, session?.created_at]);

  const eventsByLaneId = useMemo(
    () => buildSessionEventsByLane(lanes, events, laneIdByThreadId),
    [events, laneIdByThreadId, lanes],
  );
  const mainLane = activeLane === SESSION_MAIN_LANE_ID;
  const composerUsage = useSessionContext(session, eventsByLaneId.get(SESSION_MAIN_LANE_ID), mainLane);
  const entriesByLaneId = useMemo(
    () => buildSessionEntriesByLane(lanes, events, eventsByLaneId, traceStartMs, msg),
    [events, eventsByLaneId, lanes, msg, traceStartMs],
  );
  const entries = useMemo(() => entriesByLaneId.get(activeLane) ?? [], [activeLane, entriesByLaneId]);
  const openModelRequest = useMemo(
    () => latestOpenModelRequest(eventsByLaneId.get(activeLane) ?? []),
    [activeLane, eventsByLaneId],
  );
  const allEntries = useMemo(() => flattenSessionEntriesByLane(lanes, entriesByLaneId), [entriesByLaneId, lanes]);
  const inspectorEventEntries = useMemo(
    () => buildSessionEventEntries(events, 'debug', traceStartMs, msg),
    [events, msg, traceStartMs],
  );
  const filteredEntries = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return needle ? entries.filter((entry) => entry.searchText.includes(needle)) : entries;
  }, [entries, query]);
  const selectedEntry = useMemo(
    () => resolveSelectedSessionEventEntry(filteredEntries, selectedEntryId),
    [filteredEntries, selectedEntryId],
  );
  const selectedEntryInAnyLane = useMemo(
    () => resolveSelectedSessionEventEntry(allEntries, selectedEntryId),
    [allEntries, selectedEntryId],
  );
  const selectedInspectorEntry = useMemo(
    () => resolveSelectedSessionEventEntry(inspectorEventEntries, selectedEntryId) ?? selectedEntryInAnyLane,
    [inspectorEventEntries, selectedEntryId, selectedEntryInAnyLane],
  );
  const hoveredEntryInAnyLane = useMemo(
    () => resolveSelectedSessionEventEntry(allEntries, hoveredEventId),
    [allEntries, hoveredEventId],
  );
  const hoveredInspectorEntry = useMemo(
    () => resolveSelectedSessionEventEntry(inspectorEventEntries, hoveredEventId) ?? hoveredEntryInAnyLane,
    [hoveredEntryInAnyLane, hoveredEventId, inspectorEventEntries],
  );
  const hoveredInspectorEventId = hoveredInspectorEntry
    ? sessionEventEntrySelectionId(hoveredInspectorEntry)
    : hoveredEventId;
  const hasFilter = query.trim().length > 0 || activeLane !== SESSION_MAIN_LANE_ID;
  const timeline = useMemo(
    () => buildSessionTimeline(lanes, entriesByLaneId, laneIdByThreadId),
    [entriesByLaneId, lanes, laneIdByThreadId],
  );
  const timelineVisibleIds = useMemo(
    () => buildSessionTimelineVisibleIds(filteredEntries, timeline, activeLane, query),
    [activeLane, filteredEntries, query, timeline],
  );
  const summary = useMemo(
    () => (session ? buildSessionDetailSummary(session, events, formatters, msg, summaryClock) : null),
    [events, formatters, msg, session, summaryClock],
  );
  const currentViewCopyPayload = useMemo(() => sessionDetailEventCopyPayload(filteredEntries), [filteredEntries]);
  const fullTranscriptCopyPayload = useMemo(() => sessionDetailEventCopyPayload(entries), [entries]);
  const actionEntries = activeLane === SESSION_MAIN_LANE_ID ? allEntries : entries;
  const requiresActionEventIDs = useMemo(() => latestRequiresActionEventIDs(events), [events]);
  const activeAwaitingToolCall = useMemo(
    () => findActiveAwaitingToolCall(actionEntries, requiresActionEventIDs),
    [actionEntries, requiresActionEventIDs],
  );

  const handleToolConfirmation = useCallback(
    async (input: SessionToolConfirmationInput) => {
      if (!session?.id) {
        return;
      }
      setMutationError(null);
      try {
        const response = await postSessionToolConfirmation(session.id, input, activeWorkspaceId);
        if (response.data?.length) {
          eventData.appendPrimaryEvents(response.data);
        }
        setSession((currentSession) =>
          currentSession && currentSession.id === session.id
            ? { ...currentSession, status: 'running' }
            : currentSession,
        );
        setEventRefreshKey((value) => value + 1);
      } catch (error) {
        setMutationError(errorMessage(error));
        throw error;
      }
    },
    [activeWorkspaceId, eventData, session?.id],
  );

  useEffect(() => {
    writeSessionDetailUrlState(selectedEntryId, selectedLaneId, showArchivedLanes);
  }, [selectedEntryId, selectedLaneId, showArchivedLanes]);

  useEffect(() => {
    writeSessionInspectorUrlState(inspectorTab);
  }, [inspectorTab]);

  useEffect(() => {
    if (!metadataLoaded) {
      return;
    }
    if (!lanes.some((lane) => lane.id === selectedLaneId)) {
      setSelectedLaneId(SESSION_MAIN_LANE_ID);
      setSelectedEntryId(null);
    }
  }, [lanes, metadataLoaded, selectedLaneId]);

  useEffect(() => {
    if (!metadataLoaded || eventsLoading) {
      return;
    }
    if (selectedEntryId && selectedEntryInAnyLane && !selectedEntry) {
      setSelectedEntryId(null);
    }
  }, [eventsLoading, metadataLoaded, selectedEntry, selectedEntryId, selectedEntryInAnyLane]);

  useEffect(() => {
    if (!selectedEntryId) {
      return;
    }
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        setSelectedEntryId(null);
      }
    };
    document.addEventListener('keydown', handleKeyDown);
    return () => document.removeEventListener('keydown', handleKeyDown);
  }, [selectedEntryId]);

  const handleCopy = async (value: string, message: string) => {
    try {
      await copyText(value);
      toast.success(message);
    } catch (error) {
      setMutationError(errorMessage(error));
    }
  };
  const handleThreadClick = (threadId: string, processedAtMs: number, eventType: string) => {
    const laneId =
      laneIdByThreadId.get(threadId) ?? (lanes.some((lane) => lane.id === threadId) ? threadId : undefined);
    if (laneId === undefined) {
      return;
    }
    suppressScrollSeekUntilRef.current = sessionTimelineNow() + 200;
    setSelectedLaneId(laneId);
    const laneEntries = (entriesByLaneId.get(laneId) ?? []).filter(
      (entry): entry is Extract<SessionEventListEntry, { event: QuickstartSessionEvent }> => 'event' in entry,
    );
    const timedEntries = laneEntries.filter((entry) => hasWallClockMs(entry.processedAtMs));
    const matchingEntries = timedEntries.filter(
      (entry) => sessionEventType(entry.event) === eventType && Math.abs(entry.processedAtMs - processedAtMs) <= 2000,
    );
    const targetEntry = nearestSessionEventEntry(
      matchingEntries.length ? matchingEntries : timedEntries,
      processedAtMs,
    );
    setSelectedEntryId(targetEntry?.id ?? null);
    if (targetEntry) {
      window.setTimeout(() => scrollSessionEntryIntoView(scrollerRef.current, sessionEventEntryRowId(targetEntry)), 0);
    }
  };
  const handleSelectLane = useCallback(
    (laneId: string, targetEntryId?: string | null) => {
      suppressScrollSeekUntilRef.current = sessionTimelineNow() + 200;
      setSelectedLaneId(laneId);
      setSelectedEntryId(targetEntryId ?? null);
      if (targetEntryId) {
        const targetEntry = resolveSelectedSessionEventEntry(entriesByLaneId.get(laneId) ?? [], targetEntryId);
        window.setTimeout(
          () =>
            scrollSessionEntryToOffset(
              scrollerRef.current,
              targetEntry ? sessionEventEntryRowId(targetEntry) : targetEntryId,
            ),
          0,
        );
      } else if (scrollerRef.current) {
        scrollerRef.current.scrollTop = 0;
      }
    },
    [entriesByLaneId],
  );
  const handleTimelineSeek = useCallback((entryId: string | null) => {
    setSelectedEntryId(entryId);
  }, []);
  const handleArchive = async () => {
    if (!session) return;
    setBusyAction('archive');
    setMutationError(null);
    try {
      setSession((await archiveManagedEntity('sessions', session.id, activeWorkspaceId)) as SessionApiResponse);
      toast.success(msg('managedAgents.sessions.detail.archivedToast', 'Session archived'));
    } catch (error) {
      setMutationError(errorMessage(error));
    } finally {
      setConfirmAction(null);
      setBusyAction(null);
    }
  };
  const handleDelete = async () => {
    if (!session) return;
    setBusyAction('delete');
    setMutationError(null);
    try {
      await deleteManagedEntity('sessions', session.id, activeWorkspaceId);
      window.location.assign(listHref);
    } catch (error) {
      setMutationError(errorMessage(error));
    } finally {
      setConfirmAction(null);
      setBusyAction(null);
    }
  };
  const handleBudgetChange = async (usd: string | null) => {
    if (!session) return;
    await applyBudgetChange(session, usd, {
      workspaceId: activeWorkspaceId,
      onUpdated: (updated) =>
        setSession((current) =>
          current?.id === updated.id ? { ...current, usage: updated.usage, budget: updated.budget } : current,
        ),
      onError: setMutationError,
      onBusyChange: (busy) => setBusyAction(busy ? 'budget' : null),
      toastFor: (cents) => budgetToastMessage(cents, msg),
    });
  };
  if (loading) {
    return (
      <section className="@container min-h-[calc(100vh-48px)] text-foreground">
        <div className={SESSION_CHROME_GUTTER_CLASS_NAME}>
          <ManagedDetailBreadcrumb listHref={listHref} listLabel={listLabel} />
          <div className="mt-14 text-sm text-muted-foreground">
            {msg('managedAgents.sessions.detail.loading', 'Loading session...')}
          </div>
        </div>
      </section>
    );
  }

  if (!session || loadError || !summary) {
    return <SessionNotFound sessionId={sessionId} listHref={listHref} backLabel={backLabel} loadError={loadError} />;
  }

  const archived = Boolean(session.archived_at);
  const conversationState = sessionConversationState(session, events, budgetReached);
  const warningError = [resourceRefreshError, metadataError, eventError].find(Boolean);

  return (
    <TooltipProvider>
      <section
        className="@container relative flex min-h-0 w-full flex-1 flex-col overflow-hidden text-foreground"
        data-testid="session-detail-page"
      >
        {confirmAction ? (
          <ConfirmEntityDialog
            action={confirmAction}
            section="sessions"
            entity={session}
            busy={busyAction === confirmAction}
            onCancel={() => {
              if (!busyAction) {
                setConfirmAction(null);
              }
            }}
            onConfirm={() => {
              if (confirmAction === 'archive') {
                void handleArchive();
                return;
              }
              void handleDelete();
            }}
          />
        ) : null}
        <header className={`mb-3 min-w-0 ${SESSION_CHROME_GUTTER_CLASS_NAME}`} data-testid="session-detail-header">
          <div
            className="grid grid-cols-1 items-center gap-2 @min-[768px]:grid-cols-[minmax(0,1fr)_auto]"
            data-testid="session-detail-header-utility-row"
          >
            <ManagedDetailBreadcrumb
              listHref={listHref}
              listLabel={listLabel}
              currentLabel={
                <ResourceIdButton
                  value={session.id}
                  className="h-6 min-h-0 max-w-[min(24rem,65vw)] gap-1 rounded-md px-1.5 py-0 text-muted-foreground hover:bg-muted/60 hover:text-foreground [&_svg]:size-3"
                />
              }
              currentClassName="min-w-0"
              className="min-w-0"
            />
            <div className="flex items-center gap-2 @min-[768px]:justify-self-end">
              <DropdownMenu>
                <DropdownMenuTrigger
                  render={
                    <Button
                      type="button"
                      variant="outline"
                      size="default"
                      className="bg-background text-sm font-medium text-foreground disabled:cursor-wait disabled:opacity-60"
                      disabled={Boolean(busyAction)}
                    />
                  }
                >
                  {msg('common.actions', 'Actions')}
                  <ChevronDown className="size-4 text-muted-foreground" aria-hidden />
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-56 bg-popover">
                  <DropdownMenuItem className="h-9" onClick={() => setRefreshKey((value) => value + 1)}>
                    <RotateCcw className="size-4" aria-hidden />
                    {msg('managedAgents.sessions.detail.refresh', 'Refresh')}
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    className="h-9"
                    onClick={() =>
                      void handleCopy(
                        session.id,
                        msg('managedAgents.sessions.detail.copiedSessionId', 'Session ID copied'),
                      )
                    }
                  >
                    <Copy className="size-4" aria-hidden />
                    {msg('managedAgents.sessions.detail.copySessionId', 'Copy session ID')}
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    className="h-9"
                    onClick={() =>
                      void handleCopy(
                        currentViewCopyPayload,
                        msg('managedAgents.sessions.detail.copiedCurrentView', 'Current view copied'),
                      )
                    }
                  >
                    <Copy className="size-4" aria-hidden />
                    {msg('managedAgents.sessions.detail.copyCurrentView', 'Copy current view')}
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    className="h-9"
                    disabled={archived || busyAction === 'archive'}
                    onClick={() => setConfirmAction('archive')}
                  >
                    <Archive className="size-4" aria-hidden />
                    {msg('common.archive', 'Archive')}
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    className="h-9"
                    variant="destructive"
                    disabled={busyAction === 'delete'}
                    onClick={() => setConfirmAction('delete')}
                  >
                    <X className="size-4" aria-hidden />
                    {msg('common.delete', 'Delete')}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>

          <SessionHeaderSummary
            session={session}
            summary={summary}
            archivedLabel={msg('common.archived', 'Archived')}
          />
        </header>

        <SessionDetailAlerts
          mutationError={budgetErrorMessage(mutationError, msg, budgetReached)}
          warningError={warningError}
        />
        <SessionBudgetBannerSection
          budget={budget}
          archived={archived}
          busy={busyAction === 'budget'}
          onChangeBudget={handleBudgetChange}
        />

        <div className="min-h-0 flex-1 overflow-hidden pt-1" data-testid="session-viewer">
          <SessionDetailDeltaFramesContext.Provider value={eventData.deltaFrames}>
            <EventsTab
              activeLane={activeLane}
              archivedLaneCount={archivedLaneCount}
              childLoading={eventsLoading}
              composer={
                <SessionMessageComposer
                  key={`${activeWorkspaceId}:${session.id}`}
                  usage={composerUsage}
                  acceptingMessages={conversationState.acceptingMessages}
                  awaitingAction={requiresActionEventIDs.size > 0}
                  disabled={conversationState.composerDisabled}
                  live={conversationState.live}
                  onError={setMutationError}
                  onResourcesChanged={() => {
                    void queryClient.invalidateQueries({ queryKey: ['files', activeWorkspaceId] });
                    void queryClient.invalidateQueries({
                      queryKey: ['managed-agents', 'session-file-options', activeWorkspaceId],
                    });
                    void refreshSessionResources();
                  }}
                  onEventsChanged={() => setEventRefreshKey((value) => value + 1)}
                  onMessageSent={(sentEvents) => {
                    eventData.appendPrimaryEvents(sentEvents);
                    setSentMessageVersion((version) => version + 1);
                    setSession((currentSession) =>
                      currentSession && currentSession.id === session.id
                        ? { ...currentSession, status: 'running' }
                        : currentSession,
                    );
                  }}
                  sessionId={session.id}
                  workspaceId={activeWorkspaceId}
                />
              }
              outputFiles={(children) => (
                <SessionOutputFiles
                  session={session}
                  workspaceId={activeWorkspaceId}
                  refreshKey={refreshKey}
                  mainLane={mainLane}
                  filtered={hasFilter}
                >
                  {children}
                </SessionOutputFiles>
              )}
              entries={entries}
              emptyState={
                conversationState.acceptingMessages ? (
                  <SessionStartState
                    onStart={() =>
                      scrollerRef.current
                        ?.closest('section')
                        ?.querySelector<HTMLTextAreaElement>('[data-testid="session-message-composer"] textarea')
                        ?.focus()
                    }
                  />
                ) : undefined
              }
              events={events}
              filteredEntries={filteredEntries}
              hasFilter={hasFilter}
              hoveredEventId={hoveredEventId}
              inspector={
                <SessionInspector
                  activeTab={inspectorTab}
                  activeLane={activeLane}
                  events={events}
                  eventsByLaneId={eventsByLaneId}
                  lanes={lanes}
                  onActiveTabChange={(tab) => {
                    setInspectorTab(tab);
                    if (tab === 'resources') refreshSessionResources();
                  }}
                  onAddFileResource={handleAddFileResource}
                  onClose={() => setInspectorOpen(false)}
                  onHoverEvent={setHoveredEventId}
                  onSelectEntry={(entryId) => {
                    setSelectedEntryId(entryId);
                  }}
                  onSelectLane={(laneId) => handleSelectLane(laneId, null)}
                  refreshKey={refreshKey}
                  selectedEntry={selectedInspectorEntry}
                  hoveredEventId={hoveredInspectorEventId}
                  session={session}
                  workspaceId={activeWorkspaceId}
                />
              }
              initiallyShowInspector={inspectorTab !== 'session'}
              inspectorOpen={inspectorOpen}
              isMultiAgent={isMultiAgent}
              lanes={lanes}
              openModelRequest={openModelRequest}
              pendingAction={sessionPendingAction(
                activeAwaitingToolCall,
                handleToolConfirmation,
                conversationState.disabled,
                threadNameById,
                lanes[0].label,
              )}
              onClearFilters={() => {
                setQuery('');
                handleSelectLane(SESSION_MAIN_LANE_ID, null);
              }}
              onCopyAll={() =>
                void handleCopy(
                  fullTranscriptCopyPayload,
                  msg('managedAgents.sessions.detail.copiedFullTranscript', 'Full transcript copied'),
                )
              }
              onCloseInspector={() => setInspectorOpen(false)}
              onHoverEvent={setHoveredEventId}
              onOpenInspector={() => setInspectorOpen(true)}
              onQueryChange={setQuery}
              onSelectEntry={(entryId) => {
                setSelectedEntryId(entryId);
                if (entryId) {
                  setInspectorOpen(true);
                  setInspectorTab('events');
                }
              }}
              onSelectLane={handleSelectLane}
              onThreadClick={handleThreadClick}
              onTimelineSeek={handleTimelineSeek}
              onToggleArchivedLanes={(nextPressed) => setShowArchivedLanes(nextPressed)}
              query={query}
              scrollerRef={scrollerRef}
              selectedEntry={selectedEntry}
              selectedEntryId={selectedEntryId}
              sentMessageVersion={sentMessageVersion}
              showArchivedLanes={showArchivedLanes}
              suppressScrollSeekUntilRef={suppressScrollSeekUntilRef}
              threadNameById={threadNameById}
              timeline={timeline}
              timelineVisibleIds={timelineVisibleIds}
              traceStartMs={traceStartMs}
            />
          </SessionDetailDeltaFramesContext.Provider>
        </div>
      </section>
    </TooltipProvider>
  );
}

function SessionDetailAlerts({
  mutationError,
  warningError,
}: {
  mutationError: string | null;
  warningError?: string | null;
}) {
  return (
    <>
      {mutationError ? (
        <ManagedErrorAlert className="mx-4 mb-4 max-w-xl @min-[640px]:mx-6 @min-[1024px]:mx-8">
          {mutationError}
        </ManagedErrorAlert>
      ) : null}
      {warningError ? (
        <ManagedWarningAlert className="mx-4 mb-4 max-w-xl @min-[640px]:mx-6 @min-[1024px]:mx-8">
          {warningError}
        </ManagedWarningAlert>
      ) : null}
    </>
  );
}

function sessionSummaryRefreshInterval(session: SessionApiResponse | null) {
  return session && sessionStatusIsLive(session.status) && !session.archived_at ? 1_000 : 60_000;
}

function sessionConversationState(
  session: SessionApiResponse,
  events: QuickstartSessionEvent[],
  budgetReached: boolean,
) {
  const archived = Boolean(session.archived_at);
  const status = session.status.toLowerCase();
  const idleState = latestSessionIdlePresentationState(events);
  const disabled = archived || status === 'deleted' || status === 'terminated';
  return {
    acceptingMessages:
      !archived && !budgetReached && (status === 'queued' || (status === 'idle' && idleState !== 'awaiting_action')),
    disabled,
    composerDisabled: disabled || budgetReached,
    live: !archived && sessionStatusIsLive(status),
  };
}

export function EventsTab({
  emptyState,
  activeLane,
  archivedLaneCount,
  childLoading,
  composer,
  entries,
  events,
  filteredEntries,
  hasFilter,
  hoveredEventId,
  inspector,
  initiallyShowInspector,
  inspectorOpen,
  isMultiAgent,
  lanes,
  openModelRequest,
  pendingAction,
  outputFiles,
  onClearFilters,
  onCopyAll,
  onCloseInspector,
  onHoverEvent,
  onOpenInspector,
  onQueryChange,
  onSelectEntry,
  onSelectLane,
  onThreadClick,
  onTimelineSeek,
  onToggleArchivedLanes,
  query,
  scrollerRef,
  selectedEntry,
  selectedEntryId,
  sentMessageVersion,
  showArchivedLanes,
  suppressScrollSeekUntilRef,
  threadNameById,
  timeline,
  timelineVisibleIds,
  traceStartMs,
}: EventsTabProps) {
  const { msg } = useI18n();
  const [minimapControlsSlot, setMinimapControlsSlot] = useState<HTMLSpanElement | null>(null);
  const inspectorOpenTriggerRef = useRef<HTMLButtonElement | null>(null);
  const previousInspectorOpenRef = useRef(inspectorOpen);
  const minimapLoading = childLoading && events.length === 0;
  const hasMinimapEvents = timeline.some((lane) => lane.items.length > 0);
  useLayoutEffect(() => {
    const wasOpen = previousInspectorOpenRef.current;
    previousInspectorOpenRef.current = inspectorOpen;
    if (wasOpen && !inspectorOpen) {
      const activeElement = document.activeElement;
      if (activeElement instanceof HTMLElement && activeElement.closest('[data-testid="session-inspector"]')) {
        inspectorOpenTriggerRef.current?.focus();
      }
    } else if (!wasOpen && inspectorOpen && document.activeElement === document.body) {
      document.querySelector<HTMLElement>('[data-inspector-close]')?.focus();
    }
  }, [inspectorOpen]);
  const handleTraceNavigation = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    const eventTarget = event.target;
    if (
      event.altKey ||
      event.ctrlKey ||
      event.metaKey ||
      (eventTarget instanceof HTMLElement &&
        Boolean(eventTarget.closest('input, textarea, select, [contenteditable="true"]')))
    ) {
      return;
    }
    const target = sessionTraceKeyboardTarget(filteredEntries, selectedEntryId, event.key);
    if (!target) {
      return;
    }
    event.preventDefault();
    onSelectEntry(target.selectionId);
    window.requestAnimationFrame(() =>
      scrollSessionEntryIntoView(scrollerRef.current, sessionEventEntryRowId(target.entry)),
    );
  };
  return (
    <div
      className="flex h-full min-h-0 flex-col overflow-hidden bg-background [container-type:inline-size]"
      data-testid="events-tab"
    >
      <div
        className={`grid min-h-10 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 py-1.5 ${SESSION_CHROME_GUTTER_CLASS_NAME}`}
        data-testid="session-trace-toolbar"
      >
        <SessionTraceSearch className="w-44 min-w-0 @min-[640px]:w-56" value={query} onChange={onQueryChange} />
        <div className="flex shrink-0 items-center gap-2">
          <span ref={setMinimapControlsSlot} className="flex items-center" />
          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  aria-label={msg('managedAgents.sessions.detail.copyAll', 'Copy all')}
                  className="text-muted-foreground hover:text-foreground"
                  onClick={onCopyAll}
                />
              }
            >
              <Copy className="size-4" aria-hidden />
            </TooltipTrigger>
            <TooltipContent>{msg('managedAgents.sessions.detail.copyAll', 'Copy all')}</TooltipContent>
          </Tooltip>
          {!inspectorOpen ? (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    ref={inspectorOpenTriggerRef}
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={msg('managedAgents.sessions.inspector.label', 'Inspector')}
                    data-inspector-open=""
                    className="session-inspector-open-trigger text-muted-foreground hover:text-foreground"
                    onClick={onOpenInspector}
                  />
                }
              >
                <PanelRightOpen className="size-4" aria-hidden />
                <span className="session-inspector-open-label">
                  {msg('managedAgents.sessions.inspector.label', 'Inspector')}
                </span>
              </TooltipTrigger>
              <TooltipContent>{msg('managedAgents.sessions.inspector.label', 'Inspector')}</TooltipContent>
            </Tooltip>
          ) : null}
        </div>
      </div>

      <div className="relative" data-testid="session-minimap-rail">
        {minimapLoading ? (
          <EventsMinimapSkeleton />
        ) : hasMinimapEvents ? (
          <EventsMinimap
            lanes={timeline}
            activeLane={activeLane}
            selectedEntryId={selectedEntry?.id ?? selectedEntryId}
            hoveredEventId={resolveSelectedSessionEventEntry(entries, hoveredEventId)?.id ?? hoveredEventId}
            controlsSlot={minimapControlsSlot}
            visibleIds={timelineVisibleIds}
            scrollerRef={scrollerRef}
            suppressScrollSeekUntilRef={suppressScrollSeekUntilRef}
            onLaneChange={onSelectLane}
            onHoverEvent={onHoverEvent}
            onSeek={onTimelineSeek}
          />
        ) : null}
      </div>

      <div
        className="flex min-h-0 flex-1 flex-col overflow-hidden border-t-[0.5px] border-border"
        data-testid="session-trace-shell"
      >
        <SessionTraceWorkspaceLayout
          initiallyShowInspector={initiallyShowInspector}
          inspectorOpen={inspectorOpen}
          onInspectorCollapse={onCloseInspector}
          resizeLabel={msg('managedAgents.sessions.trace.resizeInspector', 'Resize event inspector')}
          primary={
            <div className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden" data-testid="session-transcript-pane">
              <LaneTabStrip
                lanes={lanes}
                activeLane={activeLane}
                archivedLaneCount={archivedLaneCount}
                isMultiAgent={isMultiAgent}
                selectedEntryId={selectedEntry?.id ?? selectedEntryId}
                showArchivedLanes={showArchivedLanes}
                timeline={timeline}
                timelineVisibleIds={timelineVisibleIds}
                onChange={onSelectLane}
                onToggleArchivedLanes={onToggleArchivedLanes}
              />
              <MessageScrollerProvider key={activeLane} autoScroll defaultScrollPosition="end">
                <FollowSentSessionMessage version={sentMessageVersion} />
                <MessageScroller className="min-h-0 flex-1">
                  <MessageScrollerViewport
                    ref={scrollerRef}
                    data-testid="session-trace-list-pane"
                    tabIndex={0}
                    aria-label={msg('managedAgents.sessions.trace.eventList', 'Session events')}
                    className="scrollbar-none overflow-x-hidden px-4 py-3 focus-visible:outline-none"
                    onKeyDown={handleTraceNavigation}
                  >
                    <MessageScrollerContent
                      className="mx-auto w-full max-w-[720px] pb-8"
                      data-testid="session-trace-column"
                    >
                      {childLoading && !events.length ? (
                        <SessionTraceSkeleton />
                      ) : filteredEntries.length ? (
                        (outputFiles ?? ((children) => children))(
                          <SessionTranscriptView
                            entries={entries}
                            visibleEntries={filteredEntries}
                            openModelRequest={query.trim() ? null : openModelRequest}
                            selectedEntryId={selectedEntryId}
                            hoveredEventId={hoveredEventId}
                            onHoverEvent={onHoverEvent}
                            onSelectEntry={onSelectEntry}
                            threadNameById={threadNameById}
                            onThreadClick={onThreadClick}
                            traceStartMs={traceStartMs}
                          />,
                        )
                      ) : entries.length === 0 && emptyState ? (
                        emptyState
                      ) : (
                        <SessionTraceEmpty
                          message={
                            entries.length === 0
                              ? msg(
                                  'managedAgents.sessions.trace.noEvents',
                                  'No events yet. Events will appear here as they occur.',
                                )
                              : msg(
                                  'managedAgents.sessions.trace.noMatchingEvents',
                                  'No events match the current filters.',
                                )
                          }
                          onClear={hasFilter ? onClearFilters : undefined}
                        />
                      )}
                    </MessageScrollerContent>
                  </MessageScrollerViewport>
                  <MessageScrollerButton
                    aria-label={msg('managedAgents.sessions.trace.jumpToLatest', 'Jump to latest event')}
                    className="rounded-full shadow-sm"
                  >
                    <ArrowDown className="size-4" aria-hidden />
                    <span className="sr-only">
                      {msg('managedAgents.sessions.trace.jumpToLatest', 'Jump to latest event')}
                    </span>
                  </MessageScrollerButton>
                </MessageScroller>
              </MessageScrollerProvider>
              {pendingAction ? (
                <div className="flex-none px-4 pt-2" data-testid="session-pending-action">
                  <div className="mx-auto w-full max-w-[720px]">{pendingAction}</div>
                </div>
              ) : null}
              {composer}
            </div>
          }
          inspector={inspector}
        />
      </div>
    </div>
  );
}
