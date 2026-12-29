import { useVirtualizer } from '@tanstack/react-virtual';
import clsx from 'clsx';
import { memo, type MutableRefObject, type ReactNode, type RefObject, useEffect, useMemo } from 'react';
import { useI18n } from '../../../shared/i18n';
import { Message, MessageContent } from '../../../shared/ui/message';
import { MessageScrollerItem } from '../../../shared/ui/message-scroller';
import { type QuickstartSessionEvent, type SessionEventListEntry, type SessionEventUsage } from '../types';
import { useSessionFiles } from './SessionFileContext';
import { SessionOutputFileList } from './SessionOutputFiles';
import {
  sessionEventEntryMatchesSelectedId,
  sessionEventEntryRowId,
  sessionEventEntrySelectionId,
} from './sessionDetailModel';
import { useSessionEntryIsHovered, useSessionHoverSetter } from './sessionHoverStore';
import { sessionMessageOutputFiles, type SessionOutputFile } from './sessionOutputModel';
import { InProgressChip, MetaStrip, SynchronizedShimmerText } from './sessionTimeline';
import {
  sessionEventElapsedTime,
  sessionEventKey,
  sessionEventProcessedTimestamp,
  sessionEventTimestamp,
  sessionSubagentName,
} from './sessionTraceModel';
import { TranscriptRow, TranscriptSpeakerHeader } from './sessionTraceRows';
import {
  buildSessionTranscriptBlocks,
  filterSessionTranscriptBlocks,
  sessionTranscriptEntryDurationMs,
  type SessionTranscriptBlock,
  type SessionTranscriptIteration,
} from './sessionTranscriptModel';
import {
  measureVirtualItemHeight,
  observeVirtualScrollRect,
  scrollVirtualizerToIndex,
  type SessionTranscriptController,
  virtualScrollToFn,
} from './sessionVirtualizer';

export const VIRTUALIZE_TRANSCRIPT_THRESHOLD = 40;
const MAX_INLINE_AGENT_TURN_ENTRIES = 8;
const TRANSCRIPT_VIRTUAL_OVERSCAN = 6;
const TRANSCRIPT_FALLBACK_WIDTH = 720;
const TRANSCRIPT_FALLBACK_HEIGHT = 800;

type AgentBlock = Extract<SessionTranscriptBlock, { kind: 'agent' }>;
type IterationMeta = ReturnType<typeof sessionTranscriptIterationMetaEntry>;

type TranscriptVirtualItem =
  | {
      kind: 'block';
      id: string;
      block: SessionTranscriptBlock;
      isFirst: boolean;
      entries: SessionEventListEntry[];
    }
  | {
      kind: 'agent_header';
      id: string;
      block: AgentBlock;
      isFirst: boolean;
      entries: SessionEventListEntry[];
    }
  | {
      kind: 'agent_entry';
      id: string;
      block: AgentBlock;
      iteration: SessionTranscriptIteration;
      entry: SessionEventListEntry;
      meta: IterationMeta;
      thinkingOnly: boolean;
      open: boolean;
      isFirstInIteration: boolean;
      isLastInIteration: boolean;
      isLastInBlock: boolean;
      entries: SessionEventListEntry[];
    };

function buildTranscriptVirtualItems(blocks: SessionTranscriptBlock[]): TranscriptVirtualItem[] {
  const items: TranscriptVirtualItem[] = [];
  blocks.forEach((block, blockIndex) => {
    const isFirst = blockIndex === 0;
    if (block.kind !== 'agent') {
      items.push({ kind: 'block', id: block.id, block, isFirst, entries: [block.entry] });
      return;
    }
    const entries = collectBlockEntries(block);
    if (entries.length <= MAX_INLINE_AGENT_TURN_ENTRIES) {
      items.push({ kind: 'block', id: block.id, block, isFirst, entries });
      return;
    }
    items.push({
      kind: 'agent_header',
      id: `${block.id}:header`,
      block,
      isFirst,
      entries: [],
    });
    block.iterations.forEach((iteration, iterationIndex) => {
      const meta = sessionTranscriptIterationMetaEntry(iteration);
      const thinkingOnly = sessionTranscriptIterationIsThinkingOnly(iteration);
      const open = iteration.entries.some(sessionTranscriptEntryIsOpen);
      const isLastIteration = iterationIndex === block.iterations.length - 1;
      iteration.entries.forEach((entry, entryIndex) => {
        items.push({
          kind: 'agent_entry',
          id: `${block.id}:${iteration.id}:${entry.id}`,
          block,
          iteration,
          entry,
          meta,
          thinkingOnly,
          open,
          isFirstInIteration: entryIndex === 0,
          isLastInIteration: entryIndex === iteration.entries.length - 1,
          isLastInBlock: isLastIteration && entryIndex === iteration.entries.length - 1,
          entries: [entry],
        });
      });
    });
  });
  return items;
}

function estimateTranscriptVirtualItemHeight(item: TranscriptVirtualItem | undefined) {
  if (!item) return 88;
  if (item.kind === 'agent_header') return 28;
  if (item.kind === 'agent_entry') return 56;
  const { block } = item;
  if (block.kind === 'user') return 72;
  if (block.kind === 'standalone') return 56;
  const entryCount = block.iterations.reduce((total, iteration) => total + Math.max(1, iteration.entries.length), 0);
  return Math.min(480, 56 + entryCount * 52);
}

function collectBlockEntries(block: SessionTranscriptBlock): SessionEventListEntry[] {
  if (block.kind === 'agent') {
    return block.iterations.flatMap((iteration) => iteration.entries);
  }
  return [block.entry];
}

function registerEntryLookupIds(entry: SessionEventListEntry, itemIndex: number, map: Map<string, number>) {
  const keys = [entry.id, sessionEventEntryRowId(entry), sessionEventEntrySelectionId(entry)];
  if ('event' in entry && typeof entry.event.id === 'string' && entry.event.id) {
    keys.push(entry.event.id);
  }
  if (entry.kind === 'tool_call') {
    if (typeof entry.resultEvent?.id === 'string') keys.push(entry.resultEvent.id);
    if (typeof entry.confirmationEvent?.id === 'string') keys.push(entry.confirmationEvent.id);
  }
  if (entry.kind === 'tool_batch') {
    entry.calls.forEach((call) => registerEntryLookupIds(call, itemIndex, map));
  }
  keys.forEach((key) => {
    if (key && !map.has(key)) {
      map.set(key, itemIndex);
    }
  });
}

function areOutputFileListsEqual(left: SessionOutputFile[] | undefined, right: SessionOutputFile[] | undefined) {
  if (left === right) return true;
  if (!left || !right || left.length !== right.length) return false;
  return left.every((file, index) => file.id === right[index].id && file.path === right[index].path);
}

function areSessionEventUsagesEqual(left: SessionEventUsage | undefined, right: SessionEventUsage | undefined) {
  if (left === right) return true;
  if (!left || !right) return false;
  return (
    left.input === right.input &&
    left.output === right.output &&
    left.input_tokens === right.input_tokens &&
    left.output_tokens === right.output_tokens &&
    left.cache_creation_input_tokens === right.cache_creation_input_tokens &&
    left.cache_read_input_tokens === right.cache_read_input_tokens
  );
}

function areModelBracketMetadataEqual(
  left: {
    bracketId?: string;
    bracketStartMs?: number;
    bracketEndMs?: number;
    bracketOpen?: boolean;
    inferenceMs?: number;
    usage?: SessionEventUsage;
  },
  right: {
    bracketId?: string;
    bracketStartMs?: number;
    bracketEndMs?: number;
    bracketOpen?: boolean;
    inferenceMs?: number;
    usage?: SessionEventUsage;
  },
) {
  return (
    left.bracketId === right.bracketId &&
    left.bracketStartMs === right.bracketStartMs &&
    left.bracketEndMs === right.bracketEndMs &&
    left.bracketOpen === right.bracketOpen &&
    left.inferenceMs === right.inferenceMs &&
    areSessionEventUsagesEqual(left.usage, right.usage)
  );
}

function areIterationMetaEqual(left: IterationMeta, right: IterationMeta) {
  if (left === right) return true;
  if (!left || !right) return false;
  return (
    left.durationMs === right.durationMs &&
    left.lifecycle === right.lifecycle &&
    left.isError === right.isError &&
    left.relativeTime === right.relativeTime &&
    left.processedAtMs === right.processedAtMs &&
    areSessionEventUsagesEqual(left.usage, right.usage)
  );
}

function areToolCallEntriesEqual(
  left: Extract<SessionEventListEntry, { kind: 'tool_call' }>,
  right: Extract<SessionEventListEntry, { kind: 'tool_call' }>,
) {
  return (
    left.lifecycle === right.lifecycle &&
    left.isError === right.isError &&
    left.executionMs === right.executionMs &&
    left.event === right.event &&
    left.resultEvent === right.resultEvent &&
    left.confirmationEvent === right.confirmationEvent &&
    areModelBracketMetadataEqual(left, right)
  );
}

function areDisplayEventEntriesEqual(
  left: Extract<SessionEventListEntry, { displayEvent: unknown }>,
  right: Extract<SessionEventListEntry, { displayEvent: unknown }>,
) {
  const leftInProgress = 'inProgress' in left ? left.inProgress : undefined;
  const rightInProgress = 'inProgress' in right ? right.inProgress : undefined;
  return (
    leftInProgress === rightInProgress &&
    left.isError === right.isError &&
    left.displayEvent.isStreaming === right.displayEvent.isStreaming &&
    left.displayEvent.content === right.displayEvent.content &&
    left.displayEvent.label === right.displayEvent.label &&
    left.traceEntry.state === right.traceEntry.state &&
    left.traceEntry.preview === right.traceEntry.preview &&
    left.event === right.event &&
    areModelBracketMetadataEqual(left, right)
  );
}

function areSessionEntriesEqual(left: SessionEventListEntry, right: SessionEventListEntry): boolean {
  if (left === right) return true;
  if (
    left.kind !== right.kind ||
    left.id !== right.id ||
    left.processedAtMs !== right.processedAtMs ||
    left.relativeTime !== right.relativeTime
  ) {
    return false;
  }
  if (left.kind === 'idle_gap' && right.kind === 'idle_gap') {
    return left.durationMs === right.durationMs && left.createdAtMs === right.createdAtMs;
  }
  if (left.kind === 'tool_call' && right.kind === 'tool_call') {
    return areToolCallEntriesEqual(left, right);
  }
  if (left.kind === 'tool_batch' && right.kind === 'tool_batch') {
    return (
      left.calls.length === right.calls.length &&
      left.calls.every((call, index) => areSessionEntriesEqual(call, right.calls[index]))
    );
  }
  if ('displayEvent' in left && 'displayEvent' in right) {
    return areDisplayEventEntriesEqual(left, right);
  }
  return false;
}

function areTranscriptBlocksEqual(left: SessionTranscriptBlock, right: SessionTranscriptBlock): boolean {
  if (left === right) return true;
  if (left.kind !== right.kind || left.id !== right.id) return false;
  if (left.kind === 'agent' && right.kind === 'agent') {
    if (
      left.speakerLabel !== right.speakerLabel ||
      !areSessionEntriesEqual(left.headerEntry, right.headerEntry) ||
      left.iterations.length !== right.iterations.length
    ) {
      return false;
    }
    return left.iterations.every((iteration, index) => {
      const other = right.iterations[index];
      return (
        iteration.id === other.id &&
        iteration.bracketId === other.bracketId &&
        iteration.entries.length === other.entries.length &&
        iteration.entries.every((entry, entryIndex) => areSessionEntriesEqual(entry, other.entries[entryIndex]))
      );
    });
  }
  if (left.kind !== 'agent' && right.kind !== 'agent') {
    return areSessionEntriesEqual(left.entry, right.entry);
  }
  return false;
}

const TranscriptEntrySlot = memo(function TranscriptEntrySlot({
  entry,
  presentation,
  selected,
  fallbackHoveredEventId,
  onHoverEvent,
  onSelectEntry,
  threadNameById,
  onThreadClick,
}: {
  entry: SessionEventListEntry;
  presentation: 'standalone' | 'iteration';
  selected: boolean;
  fallbackHoveredEventId: string | null;
  onHoverEvent?: (entryId: string | null) => void;
  onSelectEntry: (entryId: string | null) => void;
  threadNameById: Map<string, string>;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
}) {
  const entryId = sessionEventEntrySelectionId(entry);
  const hovered = useSessionEntryIsHovered(entry, fallbackHoveredEventId);
  const setHovered = useSessionHoverSetter(onHoverEvent);
  return (
    <div
      data-transcript-entry-hovered={hovered || undefined}
      className={clsx(
        'contents',
        hovered &&
          '[&_[data-transcript-header]]:bg-session-hover [&_[data-transcript-message-body]]:!bg-session-hover [&_[data-transcript-thinking-row]]:bg-session-hover [&_[data-transcript-tool-row]]:bg-session-hover',
      )}
      onMouseEnter={() => entryId && setHovered(entryId)}
      onMouseLeave={() => setHovered(null)}
    >
      <TranscriptRow
        entry={entry}
        selected={selected}
        onSelect={() => onSelectEntry(entryId)}
        threadNameById={threadNameById}
        onThreadClick={onThreadClick}
        presentation={presentation}
      />
    </div>
  );
});

type TranscriptBlockItemProps = {
  block: SessionTranscriptBlock;
  isFirst: boolean;
  selectedEntryId: string | null;
  fallbackHoveredEventId: string | null;
  onHoverEvent?: (entryId: string | null) => void;
  onSelectEntry: (entryId: string | null) => void;
  threadNameById: Map<string, string>;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
  generatingLabel: string;
  workspaceId: string | null;
  outputFilesByEntryId: Array<[string, SessionOutputFile[]]>;
};

function areBlockOutputFilesEqual(
  left: Array<[string, SessionOutputFile[]]>,
  right: Array<[string, SessionOutputFile[]]>,
) {
  if (left.length !== right.length) return false;
  return left.every(([id, files], index) => id === right[index][0] && areOutputFileListsEqual(files, right[index][1]));
}

const MemoTranscriptBlock = memo(
  function TranscriptBlockItem({
    block,
    isFirst,
    selectedEntryId,
    fallbackHoveredEventId,
    onHoverEvent,
    onSelectEntry,
    threadNameById,
    onThreadClick,
    generatingLabel,
    workspaceId,
    outputFilesByEntryId,
  }: TranscriptBlockItemProps) {
    const renderEntry = (entry: SessionEventListEntry, presentation: 'standalone' | 'iteration') => (
      <TranscriptEntrySlot
        key={entry.id}
        entry={entry}
        presentation={presentation}
        selected={sessionEventEntryMatchesSelectedId(entry, selectedEntryId)}
        fallbackHoveredEventId={fallbackHoveredEventId}
        onHoverEvent={onHoverEvent}
        onSelectEntry={onSelectEntry}
        threadNameById={threadNameById}
        onThreadClick={onThreadClick}
      />
    );

    const outputFileNodes = workspaceId
      ? outputFilesByEntryId.map(([entryId, files]) => (
          <SessionOutputFileList key={entryId} files={files} workspaceId={workspaceId} />
        ))
      : null;

    if (block.kind === 'user') {
      return (
        <MessageScrollerItem messageId={block.id} className={isFirst ? 'mt-1.5' : 'mt-3'}>
          <Message align="end" data-transcript-block="user" className="items-start">
            <MessageContent className="w-auto max-w-[92%] gap-0 sm:max-w-[80%]">
              {renderEntry(block.entry, 'standalone')}
            </MessageContent>
          </Message>
        </MessageScrollerItem>
      );
    }

    if (block.kind === 'standalone') {
      const alignment = sessionTranscriptStandaloneMessageAlignment(block.entry);
      if (alignment) {
        return (
          <MessageScrollerItem messageId={block.id} className={isFirst ? 'mt-1.5' : 'mt-3'}>
            <Message align={alignment} data-transcript-block="standalone-message" className="items-start">
              <MessageContent
                className={clsx('gap-0', alignment === 'end' ? 'w-auto max-w-[92%] sm:max-w-[80%]' : 'w-full')}
              >
                {renderEntry(block.entry, 'standalone')}
              </MessageContent>
            </Message>
            {outputFileNodes}
          </MessageScrollerItem>
        );
      }
      return (
        <MessageScrollerItem messageId={block.id} className="mt-1.5 py-0.5">
          {renderEntry(block.entry, 'standalone')}
        </MessageScrollerItem>
      );
    }

    const selected = block.iterations.some((iteration) =>
      iteration.entries.some((entry) => sessionEventEntryMatchesSelectedId(entry, selectedEntryId)),
    );
    const open = sessionTranscriptBlockIsOpen(block);
    return (
      <MessageScrollerItem messageId={block.id} className={isFirst ? undefined : 'mt-[6px]'}>
        <Message
          align="start"
          data-transcript-block="agent"
          data-open={open || undefined}
          data-entering={open || undefined}
          className="-mx-[10px] w-[calc(100%+20px)] items-start px-[10px] py-[2px]"
        >
          <MessageContent className="w-full gap-0">
            <TranscriptSpeakerHeader
              label={block.speakerLabel}
              speaker="agent"
              processedAtMs={block.headerEntry.processedAtMs}
              relativeTime={block.headerEntry.relativeTime}
              selected={selected}
              onSelect={() => onSelectEntry(sessionEventEntrySelectionId(block.headerEntry))}
            />
            <div className="mt-[3px]">
              {block.iterations.map((iteration) => (
                <TranscriptIteration key={iteration.id} iteration={iteration} generatingLabel={generatingLabel}>
                  {iteration.entries.map((entry) => renderEntry(entry, 'iteration'))}
                </TranscriptIteration>
              ))}
            </div>
          </MessageContent>
        </Message>
        {outputFileNodes}
      </MessageScrollerItem>
    );
  },
  (prev, next) =>
    prev.isFirst === next.isFirst &&
    prev.selectedEntryId === next.selectedEntryId &&
    prev.fallbackHoveredEventId === next.fallbackHoveredEventId &&
    prev.generatingLabel === next.generatingLabel &&
    prev.workspaceId === next.workspaceId &&
    prev.onHoverEvent === next.onHoverEvent &&
    prev.onSelectEntry === next.onSelectEntry &&
    prev.threadNameById === next.threadNameById &&
    prev.onThreadClick === next.onThreadClick &&
    areTranscriptBlocksEqual(prev.block, next.block) &&
    areBlockOutputFilesEqual(prev.outputFilesByEntryId, next.outputFilesByEntryId),
);

const MemoAgentEntrySlice = memo(
  function AgentEntrySlice({
    item,
    selected,
    fallbackHoveredEventId,
    onHoverEvent,
    onSelectEntry,
    threadNameById,
    onThreadClick,
    generatingLabel,
    workspaceId,
    outputFiles,
  }: {
    item: Extract<TranscriptVirtualItem, { kind: 'agent_entry' }>;
    selected: boolean;
    fallbackHoveredEventId: string | null;
    onHoverEvent?: (entryId: string | null) => void;
    onSelectEntry: (entryId: string | null) => void;
    threadNameById: Map<string, string>;
    onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
    generatingLabel: string;
    workspaceId: string | null;
    outputFiles: SessionOutputFile[] | undefined;
  }) {
    return (
      <MessageScrollerItem messageId={item.id}>
        <div
          data-transcript-block="agent-slice"
          data-transcript-iteration={item.iteration.bracketId}
          data-thinking-only={item.thinkingOnly || undefined}
          className={clsx(
            'group/iteration relative flex min-w-0 flex-col border-x-[0.5px] border-session-border bg-session-surface px-[10px]',
            item.isFirstInIteration && 'rounded-t-[10px] border-t-[0.5px] pt-1',
            item.isLastInIteration && 'rounded-b-[10px] border-b-[0.5px] pb-1',
            item.isLastInIteration && !item.isLastInBlock && 'mb-[5px]',
          )}
        >
          {item.isFirstInIteration && (item.meta || item.open) ? (
            <div
              className={clsx(
                'pointer-events-none absolute -top-2 right-2.5 z-10 flex items-center gap-2 rounded-full border-[0.5px] border-session-border bg-popover px-2 py-0.5 opacity-0 shadow-xs transition-opacity group-hover/iteration:pointer-events-auto group-hover/iteration:opacity-100 group-focus-within/iteration:pointer-events-auto group-focus-within/iteration:opacity-100',
                item.open && 'pointer-events-auto opacity-100',
              )}
            >
              {item.open && item.meta?.lifecycle !== 'running' ? <InProgressChip label={generatingLabel} /> : null}
              {item.meta ? (
                <MetaStrip
                  usage={item.meta.usage}
                  durationMs={item.meta.durationMs}
                  lifecycle={item.meta.lifecycle}
                  isError={item.meta.isError}
                  relativeTime={item.meta.relativeTime}
                  processedAtMs={item.meta.processedAtMs}
                />
              ) : null}
            </div>
          ) : null}
          <TranscriptEntrySlot
            entry={item.entry}
            presentation="iteration"
            selected={selected}
            fallbackHoveredEventId={fallbackHoveredEventId}
            onHoverEvent={onHoverEvent}
            onSelectEntry={onSelectEntry}
            threadNameById={threadNameById}
            onThreadClick={onThreadClick}
          />
        </div>
        {workspaceId && outputFiles?.length ? (
          <SessionOutputFileList files={outputFiles} workspaceId={workspaceId} />
        ) : null}
      </MessageScrollerItem>
    );
  },
  (prev, next) =>
    prev.selected === next.selected &&
    prev.fallbackHoveredEventId === next.fallbackHoveredEventId &&
    prev.generatingLabel === next.generatingLabel &&
    prev.workspaceId === next.workspaceId &&
    prev.onHoverEvent === next.onHoverEvent &&
    prev.onSelectEntry === next.onSelectEntry &&
    prev.threadNameById === next.threadNameById &&
    prev.onThreadClick === next.onThreadClick &&
    prev.item.isFirstInIteration === next.item.isFirstInIteration &&
    prev.item.isLastInIteration === next.item.isLastInIteration &&
    prev.item.isLastInBlock === next.item.isLastInBlock &&
    prev.item.thinkingOnly === next.item.thinkingOnly &&
    prev.item.open === next.item.open &&
    areIterationMetaEqual(prev.item.meta, next.item.meta) &&
    areSessionEntriesEqual(prev.item.entry, next.item.entry) &&
    areOutputFileListsEqual(prev.outputFiles, next.outputFiles),
);

function blockMatchesId(block: SessionTranscriptBlock, targetId: string | null) {
  if (!targetId) return false;
  return collectBlockEntries(block).some((entry) => sessionEventEntryMatchesSelectedId(entry, targetId));
}

function blockOutputFiles(
  block: SessionTranscriptBlock,
  filesByMessage: Map<string, SessionOutputFile[]>,
): Array<[string, SessionOutputFile[]]> {
  const entries = collectBlockEntries(block);
  const result: Array<[string, SessionOutputFile[]]> = [];
  for (const entry of entries) {
    const files = filesByMessage.get(entry.id);
    if (files?.length) {
      result.push([entry.id, files]);
    }
  }
  return result;
}

function collectVisibleVirtualRowIds(
  scroller: HTMLDivElement,
  virtualItems: Array<{ index: number; start: number; end: number }>,
  itemRowIds: string[][],
) {
  const top = scroller.scrollTop;
  const bottom = top + (scroller.clientHeight || TRANSCRIPT_FALLBACK_HEIGHT);
  const scrollerRect = scroller.getBoundingClientRect();
  const hasMeasuredViewport = scrollerRect.height > 0;
  const ids = new Set<string>();
  for (const item of virtualItems) {
    if (item.end < top || item.start > bottom) continue;
    const rowIds = itemRowIds[item.index];
    if (!rowIds?.length) continue;
    if (rowIds.length === 1 || !hasMeasuredViewport) {
      rowIds.forEach((rowId) => ids.add(rowId));
      continue;
    }
    const container = scroller.querySelector<HTMLElement>(`[data-index="${item.index}"]`);
    const rowElements = container?.querySelectorAll<HTMLElement>('[data-event-id]');
    if (!rowElements?.length) {
      rowIds.forEach((rowId) => ids.add(rowId));
      continue;
    }
    let measuredAny = false;
    for (const element of rowElements) {
      const rowId = element.dataset.eventId;
      if (!rowId) continue;
      const rect = element.getBoundingClientRect();
      if (rect.height <= 0 && rect.top === 0 && rect.bottom === 0) continue;
      measuredAny = true;
      if (rect.bottom >= scrollerRect.top && rect.top <= scrollerRect.bottom) {
        ids.add(rowId);
      }
    }
    if (!measuredAny) {
      rowIds.forEach((rowId) => ids.add(rowId));
    }
  }
  return ids;
}

export const SessionTranscriptView = memo(function SessionTranscriptView({
  entries,
  visibleEntries = entries,
  hoveredEventId = null,
  selectedEntryId,
  onHoverEvent,
  onSelectEntry,
  threadNameById,
  onThreadClick,
  openModelRequest = null,
  traceStartMs = 0,
  scrollerRef,
  controllerRef,
}: {
  entries: SessionEventListEntry[];
  visibleEntries?: SessionEventListEntry[];
  hoveredEventId?: string | null;
  selectedEntryId: string | null;
  onHoverEvent?: (entryId: string | null) => void;
  onSelectEntry: (entryId: string | null) => void;
  threadNameById: Map<string, string>;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
  openModelRequest?: QuickstartSessionEvent | null;
  traceStartMs?: number;
  scrollerRef?: RefObject<HTMLDivElement | null>;
  controllerRef?: MutableRefObject<SessionTranscriptController | null>;
}) {
  const { msg } = useI18n();
  const generatingLabel = msg('managedAgents.sessions.trace.generatingEllipsis', 'Generating…');
  const sessionFiles = useSessionFiles();
  const filesByMessage = useMemo(
    () =>
      sessionMessageOutputFiles(entries, sessionFiles?.files ?? [], Boolean(sessionFiles?.running || openModelRequest)),
    [entries, openModelRequest, sessionFiles?.files, sessionFiles?.running],
  );
  const transcriptBlocks = useMemo(() => buildSessionTranscriptBlocks(entries), [entries]);
  const blocks = useMemo(() => {
    if (visibleEntries === entries) {
      return transcriptBlocks;
    }
    const visibleIds = new Set(visibleEntries.map((entry) => entry.id));
    return filterSessionTranscriptBlocks(transcriptBlocks, (entry) => visibleIds.has(entry.id));
  }, [entries, transcriptBlocks, visibleEntries]);
  const showEmptyOpenTurn = useMemo(
    () =>
      openModelRequest !== null &&
      !transcriptBlocks.some((block) => block.kind === 'agent' && sessionTranscriptBlockIsOpen(block)),
    [openModelRequest, transcriptBlocks],
  );
  const virtualItemsList = useMemo(() => buildTranscriptVirtualItems(blocks), [blocks]);
  const itemIndexByEventId = useMemo(() => {
    const map = new Map<string, number>();
    virtualItemsList.forEach((item, index) => {
      item.entries.forEach((entry) => registerEntryLookupIds(entry, index, map));
    });
    return map;
  }, [virtualItemsList]);
  const itemRowIds = useMemo(
    () => virtualItemsList.map((item) => item.entries.map((entry) => sessionEventEntryRowId(entry))),
    [virtualItemsList],
  );
  const totalItems = virtualItemsList.length + (showEmptyOpenTurn ? 1 : 0);
  const virtualized = Boolean(scrollerRef) && virtualItemsList.length > VIRTUALIZE_TRANSCRIPT_THRESHOLD;
  const virtualizer = useVirtualizer({
    count: virtualized ? totalItems : 0,
    enabled: virtualized,
    useFlushSync: false,
    getScrollElement: () => scrollerRef?.current ?? null,
    estimateSize: (index) => estimateTranscriptVirtualItemHeight(virtualItemsList[index]),
    getItemKey: (index) =>
      virtualItemsList[index]?.id ?? (openModelRequest ? `pending-${sessionEventKey(openModelRequest)}` : index),
    overscan: TRANSCRIPT_VIRTUAL_OVERSCAN,
    initialRect: { width: TRANSCRIPT_FALLBACK_WIDTH, height: TRANSCRIPT_FALLBACK_HEIGHT },
    observeElementRect: (instance, callback) =>
      observeVirtualScrollRect(instance, callback, TRANSCRIPT_FALLBACK_WIDTH, TRANSCRIPT_FALLBACK_HEIGHT),
    measureElement: measureVirtualItemHeight,
    scrollToFn: virtualScrollToFn,
  });

  useEffect(() => {
    if (!controllerRef) return;
    controllerRef.current = {
      scrollToEntryId: (entryId, align = 'center') => {
        if (!virtualized) return false;
        const index = itemIndexByEventId.get(entryId);
        if (index === undefined) return false;
        const targetItem = virtualItemsList[index];
        const exactRow = targetItem?.entries.find(
          (entry) => sessionEventEntryRowId(entry) === entryId || sessionEventEntryMatchesSelectedId(entry, entryId),
        );
        scrollVirtualizerToIndex(virtualizer, index, align, exactRow ? sessionEventEntryRowId(exactRow) : entryId);
        return true;
      },
      getVisibleRowIds: () => {
        if (!virtualized) return null;
        const scroller = scrollerRef?.current;
        if (!scroller) return new Set<string>();
        return collectVisibleVirtualRowIds(scroller, virtualizer.getVirtualItems(), itemRowIds);
      },
    };
    return () => {
      controllerRef.current = null;
    };
  }, [controllerRef, itemIndexByEventId, itemRowIds, scrollerRef, virtualItemsList, virtualized, virtualizer]);

  const workspaceId = sessionFiles?.workspaceId ?? null;
  const renderBlock = (block: SessionTranscriptBlock, isFirst: boolean) => (
    <MemoTranscriptBlock
      key={block.id}
      block={block}
      isFirst={isFirst}
      selectedEntryId={blockMatchesId(block, selectedEntryId) ? selectedEntryId : null}
      fallbackHoveredEventId={blockMatchesId(block, hoveredEventId) ? hoveredEventId : null}
      onHoverEvent={onHoverEvent}
      onSelectEntry={onSelectEntry}
      threadNameById={threadNameById}
      onThreadClick={onThreadClick}
      generatingLabel={generatingLabel}
      workspaceId={workspaceId}
      outputFilesByEntryId={blockOutputFiles(block, filesByMessage)}
    />
  );

  const renderVirtualItem = (item: TranscriptVirtualItem) => {
    if (item.kind === 'block') {
      return renderBlock(item.block, item.isFirst);
    }
    if (item.kind === 'agent_header') {
      const selected = blockMatchesId(item.block, selectedEntryId);
      return (
        <MessageScrollerItem messageId={item.id} className={item.isFirst ? undefined : 'mt-[6px]'}>
          <div className="-mx-[10px] w-[calc(100%+20px)] px-[10px] pt-[2px] pb-[3px]">
            <TranscriptSpeakerHeader
              label={item.block.speakerLabel}
              speaker="agent"
              processedAtMs={item.block.headerEntry.processedAtMs}
              relativeTime={item.block.headerEntry.relativeTime}
              selected={selected}
              onSelect={() => onSelectEntry(sessionEventEntrySelectionId(item.block.headerEntry))}
            />
          </div>
        </MessageScrollerItem>
      );
    }
    return (
      <MemoAgentEntrySlice
        key={item.id}
        item={item}
        selected={sessionEventEntryMatchesSelectedId(item.entry, selectedEntryId)}
        fallbackHoveredEventId={sessionEventEntryMatchesSelectedId(item.entry, hoveredEventId) ? hoveredEventId : null}
        onHoverEvent={onHoverEvent}
        onSelectEntry={onSelectEntry}
        threadNameById={threadNameById}
        onThreadClick={onThreadClick}
        generatingLabel={generatingLabel}
        workspaceId={workspaceId}
        outputFiles={filesByMessage.get(item.entry.id)}
      />
    );
  };

  if (virtualized) {
    const virtualItems = virtualizer.getVirtualItems();
    return (
      <div
        data-testid="session-transcript-virtual-list"
        style={{ height: `${virtualizer.getTotalSize()}px`, position: 'relative', width: '100%' }}
      >
        {virtualItems.map((virtualItem) => {
          const item = virtualItemsList[virtualItem.index];
          return (
            <div
              key={virtualItem.key}
              data-index={virtualItem.index}
              ref={virtualizer.measureElement}
              style={{
                position: 'absolute',
                top: 0,
                left: 0,
                width: '100%',
                transform: `translateY(${virtualItem.start}px)`,
              }}
            >
              {item ? (
                renderVirtualItem(item)
              ) : openModelRequest ? (
                <MessageScrollerItem
                  messageId={`pending-${sessionEventKey(openModelRequest)}`}
                  className={blocks.length === 0 ? undefined : 'mt-[6px]'}
                >
                  <PendingModelRequestTurn
                    event={openModelRequest}
                    generatingLabel={generatingLabel}
                    traceStartMs={traceStartMs}
                    onSelectEntry={onSelectEntry}
                  />
                </MessageScrollerItem>
              ) : null}
            </div>
          );
        })}
      </div>
    );
  }

  return (
    <>
      {blocks.map((block, index) => renderBlock(block, index === 0))}
      {showEmptyOpenTurn && openModelRequest ? (
        <MessageScrollerItem
          messageId={`pending-${sessionEventKey(openModelRequest)}`}
          className={blocks.length === 0 ? undefined : 'mt-[6px]'}
        >
          <PendingModelRequestTurn
            event={openModelRequest}
            generatingLabel={generatingLabel}
            traceStartMs={traceStartMs}
            onSelectEntry={onSelectEntry}
          />
        </MessageScrollerItem>
      ) : null}
    </>
  );
});

function PendingModelRequestTurn({
  event,
  generatingLabel,
  onSelectEntry,
  traceStartMs,
}: {
  event: QuickstartSessionEvent;
  generatingLabel: string;
  onSelectEntry: (entryId: string | null) => void;
  traceStartMs: number;
}) {
  const { msg } = useI18n();
  const eventId = sessionEventKey(event);
  const processedAtMs = sessionEventProcessedTimestamp(event) || sessionEventTimestamp(event);
  return (
    <Message
      align="start"
      data-transcript-block="agent"
      data-open="true"
      data-entering="true"
      className="-mx-[10px] w-[calc(100%+20px)] items-start px-[10px] py-[2px]"
    >
      <MessageContent className="w-full gap-0">
        <TranscriptSpeakerHeader
          label={sessionSubagentName(event) || msg('managedAgents.sessions.trace.agent', 'Agent')}
          speaker="agent"
          processedAtMs={processedAtMs}
          relativeTime={sessionEventElapsedTime(event, traceStartMs)}
          selected={false}
          onSelect={() => onSelectEntry(eventId)}
        />
        <div className="mt-[3px]">
          <TranscriptIteration
            iteration={{ id: `iteration-${eventId}`, bracketId: eventId, entries: [] }}
            eventId={eventId}
            generatingLabel={generatingLabel}
            openOverride
          >
            {null}
          </TranscriptIteration>
        </div>
      </MessageContent>
    </Message>
  );
}

function sessionTranscriptBlockIsOpen(block: Extract<SessionTranscriptBlock, { kind: 'agent' }>) {
  return block.iterations.some((iteration) => iteration.entries.some(sessionTranscriptEntryIsOpen));
}

function sessionTranscriptEntryIsOpen(entry: SessionEventListEntry) {
  if (entry.kind === 'tool_call') {
    return entry.lifecycle === 'running' || entry.lifecycle === 'awaiting_approval';
  }
  if (entry.kind === 'tool_batch') {
    return entry.calls.some(sessionTranscriptEntryIsOpen);
  }
  return 'displayEvent' in entry && Boolean(entry.inProgress || entry.displayEvent.isStreaming);
}

function sessionTranscriptStandaloneMessageAlignment(entry: SessionEventListEntry): 'start' | 'end' | null {
  if (!('displayEvent' in entry)) {
    return null;
  }
  if (entry.displayEvent.type === 'user') {
    return 'end';
  }
  if (entry.displayEvent.type === 'agent' || entry.displayEvent.type === 'thinking') {
    return 'start';
  }
  return null;
}

function TranscriptIteration({
  iteration,
  children,
  generatingLabel,
  eventId,
  openOverride = false,
}: {
  iteration: SessionTranscriptIteration;
  children: ReactNode;
  eventId?: string;
  generatingLabel: string;
  openOverride?: boolean;
}) {
  const meta = sessionTranscriptIterationMetaEntry(iteration);
  const thinkingOnly = sessionTranscriptIterationIsThinkingOnly(iteration);
  const open = openOverride || iteration.entries.some(sessionTranscriptEntryIsOpen);
  return (
    <div
      data-transcript-iteration={iteration.bracketId}
      data-event-id={eventId}
      data-thinking-only={thinkingOnly || undefined}
      className="group/iteration relative mb-[5px] flex min-w-0 flex-col rounded-[10px] border-[0.5px] border-session-border bg-session-surface px-[10px] py-1 last:mb-0"
    >
      {meta || open ? (
        <div
          className={clsx(
            'pointer-events-none absolute -top-2 right-2.5 z-10 flex items-center gap-2 rounded-full border-[0.5px] border-session-border bg-popover px-2 py-0.5 opacity-0 shadow-xs transition-opacity group-hover/iteration:pointer-events-auto group-hover/iteration:opacity-100 group-focus-within/iteration:pointer-events-auto group-focus-within/iteration:opacity-100',
            open && 'pointer-events-auto opacity-100',
          )}
        >
          {open && meta?.lifecycle !== 'running' ? <InProgressChip label={generatingLabel} /> : null}
          {meta ? (
            <MetaStrip
              usage={meta.usage}
              durationMs={meta.durationMs}
              lifecycle={meta.lifecycle}
              isError={meta.isError}
              relativeTime={meta.relativeTime}
              processedAtMs={meta.processedAtMs}
            />
          ) : null}
        </div>
      ) : null}
      {open && !iteration.entries.length ? (
        <div className="-mx-1.5 px-1.5 py-0.5 text-sm leading-5 italic text-muted-foreground">
          <SynchronizedShimmerText>{generatingLabel}</SynchronizedShimmerText>
        </div>
      ) : null}
      {children}
    </div>
  );
}

function sessionTranscriptIterationIsThinkingOnly(iteration: SessionTranscriptIteration) {
  return (
    iteration.entries.length > 0 &&
    iteration.entries.every((entry) => 'displayEvent' in entry && entry.displayEvent.type === 'thinking')
  );
}

function maxNumber(values: number[]): number | undefined {
  let max = -Infinity;
  for (const value of values) {
    if (value > max) max = value;
  }
  return max === -Infinity ? undefined : max;
}

function sessionTranscriptIterationMetaEntry(iteration: SessionTranscriptIteration) {
  const entries = iteration.entries.filter((entry) => 'traceEntry' in entry);
  const latest = entries.at(-1);
  if (!latest) {
    return null;
  }
  const usageEntry = entries.find((entry) => 'usage' in entry && entry.usage.input + entry.usage.output > 0);
  const durations = entries.map(sessionTranscriptEntryDurationMs).filter((duration) => duration !== undefined);
  const lifecycleEntry = [...entries].reverse().find((entry) => 'lifecycle' in entry);
  return {
    usage: usageEntry && 'usage' in usageEntry ? usageEntry.usage : undefined,
    durationMs: maxNumber(durations),
    lifecycle: lifecycleEntry && 'lifecycle' in lifecycleEntry ? lifecycleEntry.lifecycle : undefined,
    isError: entries.some((entry) => entry.isError),
    relativeTime: latest.relativeTime,
    processedAtMs: latest.processedAtMs,
  };
}
