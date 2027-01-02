import { useVirtualizer } from '@tanstack/react-virtual';
import { useSessionFiles } from './SessionFileContext';
import { sessionMessageOutputFiles, type SessionOutputFile } from './sessionOutputModel';
import { SessionOutputFileList } from './SessionOutputFiles';
import { type QuickstartSessionEvent, type SessionEventListEntry } from '../types';
import { useI18n } from '../../../shared/i18n';
import { Message, MessageContent } from '../../../shared/ui/message';
import { MessageScrollerItem } from '../../../shared/ui/message-scroller';
import {
  registerSessionScrollToEntry,
  sessionEventEntryMatchesSelectedId,
  sessionEventEntryRowId,
  sessionEventEntrySelectionId,
  sessionEventEntrySourceIds,
} from './sessionDetailModel';
import { TranscriptRow, TranscriptSpeakerHeader } from './sessionTraceRows';
import { InProgressChip, MetaStrip, SynchronizedShimmerText } from './sessionTimeline';
import {
  buildSessionTranscriptBlocks,
  filterSessionTranscriptBlocks,
  sessionTranscriptEntryDurationMs,
  type SessionTranscriptBlock,
  type SessionTranscriptIteration,
} from './sessionTranscriptModel';
import clsx from 'clsx';
import { memo, type ReactNode, type RefObject, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import {
  sessionEventElapsedTime,
  sessionEventKey,
  sessionEventProcessedTimestamp,
  sessionEventTimestamp,
  sessionSubagentName,
} from './sessionTraceModel';

const TRANSCRIPT_VIRTUALIZE_THRESHOLD = 40;
const TRANSCRIPT_VIRTUAL_ESTIMATE_PX = 140;
const TRANSCRIPT_VIRTUAL_OVERSCAN = 6;
const EMPTY_FILES: SessionOutputFile[] = [];

function blockMatchesId(block: SessionTranscriptBlock, targetId: string | null) {
  if (!targetId) return false;
  if (block.kind !== 'agent') {
    return sessionEventEntryMatchesSelectedId(block.entry, targetId);
  }
  return block.iterations.some((iteration) =>
    iteration.entries.some((entry) => sessionEventEntryMatchesSelectedId(entry, targetId)),
  );
}

function indexBlockEventIds(block: SessionTranscriptBlock, blockIndex: number, map: Map<string, number>) {
  const addEntry = (entry: SessionEventListEntry) => {
    map.set(entry.id, blockIndex);
    map.set(sessionEventEntryRowId(entry), blockIndex);
    const sel = sessionEventEntrySelectionId(entry);
    if (sel) map.set(sel, blockIndex);
    for (const sourceId of sessionEventEntrySourceIds(entry)) {
      map.set(sourceId, blockIndex);
    }
  };
  if (block.kind !== 'agent') {
    addEntry(block.entry);
    return;
  }
  for (const iteration of block.iterations) {
    for (const entry of iteration.entries) {
      addEntry(entry);
    }
  }
}

function useScrollerViewportHeight(scrollerRef?: RefObject<HTMLDivElement | null>) {
  const [height, setHeight] = useState(0);
  useLayoutEffect(() => {
    const scroller = scrollerRef?.current;
    if (!scroller) {
      setHeight(0);
      return;
    }
    const update = () => {
      const next = scroller.clientHeight;
      setHeight((current) => (current === next ? current : next));
    };
    update();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(update);
    observer.observe(scroller);
    return () => observer.disconnect();
  }, [scrollerRef]);
  return height;
}

export const SessionTranscriptView = memo(function SessionTranscriptView({
  entries,
  visibleEntries = entries,
  hoveredEventId = null,
  selectedEntryId,
  onHoverEvent = () => {},
  onSelectEntry,
  threadNameById,
  onThreadClick,
  openModelRequest = null,
  traceStartMs = 0,
  scrollerRef,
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
}) {
  const { msg } = useI18n();
  const generatingLabel = msg('managedAgents.sessions.trace.generatingEllipsis', 'Generating…');
  const sessionFiles = useSessionFiles();
  const sessionFileList = sessionFiles?.files ?? EMPTY_FILES;
  const sessionRunning = Boolean(sessionFiles?.running || openModelRequest);
  const filesByMessage = useMemo(
    () => sessionMessageOutputFiles(entries, sessionFileList, sessionRunning),
    [entries, sessionFileList, sessionRunning],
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
  const scrollerHeight = useScrollerViewportHeight(scrollerRef);
  const shouldVirtualize =
    blocks.length > TRANSCRIPT_VIRTUALIZE_THRESHOLD && scrollerHeight > 0 && Boolean(scrollerRef);
  const workspaceId = sessionFiles?.workspaceId ?? '';
  const activeFilesByMessage = sessionFiles && filesByMessage.size > 0 ? filesByMessage : undefined;
  const openTurn = showEmptyOpenTurn ? (
    <MessageScrollerItem
      messageId={`pending-${sessionEventKey(openModelRequest!)}`}
      className={blocks.length === 0 ? undefined : 'mt-[6px]'}
    >
      <PendingModelRequestTurn
        event={openModelRequest!}
        generatingLabel={generatingLabel}
        traceStartMs={traceStartMs}
        onSelectEntry={onSelectEntry}
      />
    </MessageScrollerItem>
  ) : null;

  if (shouldVirtualize && scrollerRef) {
    return (
      <>
        <VirtualizedTranscriptBlocks
          blocks={blocks}
          scrollerRef={scrollerRef}
          selectedEntryId={selectedEntryId}
          hoveredEventId={hoveredEventId}
          filesByMessage={activeFilesByMessage}
          workspaceId={workspaceId}
          onHoverEvent={onHoverEvent}
          onSelectEntry={onSelectEntry}
          threadNameById={threadNameById}
          onThreadClick={onThreadClick}
          generatingLabel={generatingLabel}
        />
        {openTurn}
      </>
    );
  }

  return (
    <>
      {blocks.map((block, index) => (
        <SessionTranscriptBlockItem
          key={block.id}
          block={block}
          isFirst={index === 0}
          selectedEntryId={blockMatchesId(block, selectedEntryId) ? selectedEntryId : null}
          hoveredEventId={blockMatchesId(block, hoveredEventId) ? hoveredEventId : null}
          filesByMessage={activeFilesByMessage}
          workspaceId={workspaceId}
          onHoverEvent={onHoverEvent}
          onSelectEntry={onSelectEntry}
          threadNameById={threadNameById}
          onThreadClick={onThreadClick}
          generatingLabel={generatingLabel}
        />
      ))}
      {openTurn}
    </>
  );
});

const VirtualizedTranscriptBlocks = memo(function VirtualizedTranscriptBlocks({
  blocks,
  scrollerRef,
  selectedEntryId,
  hoveredEventId,
  filesByMessage,
  workspaceId,
  onHoverEvent,
  onSelectEntry,
  threadNameById,
  onThreadClick,
  generatingLabel,
}: {
  blocks: SessionTranscriptBlock[];
  scrollerRef: RefObject<HTMLDivElement | null>;
  selectedEntryId: string | null;
  hoveredEventId: string | null;
  filesByMessage?: Map<string, SessionOutputFile[]>;
  workspaceId: string;
  onHoverEvent: (entryId: string | null) => void;
  onSelectEntry: (entryId: string | null) => void;
  threadNameById: Map<string, string>;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
  generatingLabel: string;
}) {
  const blockIndexByEventId = useMemo(() => {
    const map = new Map<string, number>();
    for (let index = 0; index < blocks.length; index += 1) {
      indexBlockEventIds(blocks[index], index, map);
    }
    return map;
  }, [blocks]);

  const virtualizer = useVirtualizer({
    count: blocks.length,
    getScrollElement: () => scrollerRef.current,
    estimateSize: () => TRANSCRIPT_VIRTUAL_ESTIMATE_PX,
    overscan: TRANSCRIPT_VIRTUAL_OVERSCAN,
    getItemKey: (index) => blocks[index]?.id ?? index,
  });

  const initialEndAlignedRef = useRef(false);
  useLayoutEffect(() => {
    if (!initialEndAlignedRef.current && blocks.length > 0) {
      initialEndAlignedRef.current = true;
      virtualizer.scrollToIndex(blocks.length - 1, { align: 'end' });
    }
  }, [blocks.length, virtualizer]);

  useEffect(() => {
    const scroller = scrollerRef.current;
    if (!scroller) return;
    registerSessionScrollToEntry(scroller, (entryId) => {
      const targetIndex = blockIndexByEventId.get(entryId);
      if (targetIndex === undefined) return false;
      virtualizer.scrollToIndex(targetIndex, { align: 'start' });
      return true;
    });
    return () => registerSessionScrollToEntry(scroller, null);
  }, [blockIndexByEventId, scrollerRef, virtualizer]);

  const virtualItems = virtualizer.getVirtualItems();
  return (
    <div
      data-testid="session-transcript-virtual-list"
      style={{ height: `${virtualizer.getTotalSize()}px`, position: 'relative', width: '100%' }}
    >
      {virtualItems.map((virtualItem) => {
        const block = blocks[virtualItem.index];
        if (!block) return null;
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
            <SessionTranscriptBlockItem
              block={block}
              isFirst={virtualItem.index === 0}
              selectedEntryId={blockMatchesId(block, selectedEntryId) ? selectedEntryId : null}
              hoveredEventId={blockMatchesId(block, hoveredEventId) ? hoveredEventId : null}
              filesByMessage={filesByMessage}
              workspaceId={workspaceId}
              onHoverEvent={onHoverEvent}
              onSelectEntry={onSelectEntry}
              threadNameById={threadNameById}
              onThreadClick={onThreadClick}
              generatingLabel={generatingLabel}
            />
          </div>
        );
      })}
    </div>
  );
});

const SessionTranscriptBlockItem = memo(function SessionTranscriptBlockItem({
  block,
  isFirst,
  selectedEntryId,
  hoveredEventId,
  filesByMessage,
  workspaceId,
  onHoverEvent,
  onSelectEntry,
  threadNameById,
  onThreadClick,
  generatingLabel,
}: {
  block: SessionTranscriptBlock;
  isFirst: boolean;
  selectedEntryId: string | null;
  hoveredEventId: string | null;
  filesByMessage?: Map<string, SessionOutputFile[]>;
  workspaceId: string;
  onHoverEvent: (entryId: string | null) => void;
  onSelectEntry: (entryId: string | null) => void;
  threadNameById: Map<string, string>;
  onThreadClick: (threadId: string, processedAtMs: number, eventType: string) => void;
  generatingLabel: string;
}) {
  const renderEntry = (entry: SessionEventListEntry, presentation: 'standalone' | 'iteration') => {
    const entryId = sessionEventEntrySelectionId(entry);
    const hovered = sessionEventEntryMatchesSelectedId(entry, hoveredEventId);
    return (
      <div
        key={entry.id}
        data-transcript-entry-hovered={hovered || undefined}
        className={clsx(
          'contents',
          hovered &&
            '[&_[data-transcript-header]]:bg-session-hover [&_[data-transcript-message-body]]:!bg-session-hover [&_[data-transcript-thinking-row]]:bg-session-hover [&_[data-transcript-tool-row]]:bg-session-hover',
        )}
        onMouseEnter={() => entryId && onHoverEvent(entryId)}
        onMouseLeave={() => onHoverEvent(null)}
      >
        <TranscriptRow
          entry={entry}
          selected={sessionEventEntryMatchesSelectedId(entry, selectedEntryId)}
          onSelect={() => onSelectEntry(entryId)}
          threadNameById={threadNameById}
          onThreadClick={onThreadClick}
          presentation={presentation}
        />
      </div>
    );
  };

  const renderOutputFiles = (entry: SessionEventListEntry) =>
    filesByMessage?.has(entry.id) ? (
      <SessionOutputFileList key={entry.id} files={filesByMessage.get(entry.id)!} workspaceId={workspaceId} />
    ) : null;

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
          {renderOutputFiles(block.entry)}
        </MessageScrollerItem>
      );
    }
    return (
      <MessageScrollerItem messageId={block.id} className="mt-1.5 py-0.5">
        {renderEntry(block.entry, 'standalone')}
      </MessageScrollerItem>
    );
  }
  const selected = Boolean(selectedEntryId);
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
      {filesByMessage ? block.iterations.flatMap((iteration) => iteration.entries).map(renderOutputFiles) : null}
    </MessageScrollerItem>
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
    durationMs: durations.length ? Math.max(...durations) : undefined,
    lifecycle: lifecycleEntry && 'lifecycle' in lifecycleEntry ? lifecycleEntry.lifecycle : undefined,
    isError: entries.some((entry) => entry.isError),
    relativeTime: latest.relativeTime,
    processedAtMs: latest.processedAtMs,
  };
}
