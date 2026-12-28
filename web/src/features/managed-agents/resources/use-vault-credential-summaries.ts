import { type Dispatch, type SetStateAction, useEffect, useRef, useState } from 'react';

import { listVaultCredentials } from '../api';
import { type I18nMsg, type VaultCredentialApiResponse } from '../types';
import {
  type VaultCredentialSummaryCache,
  type VaultCredentialSummaryLoadState,
  vaultCredentialNames,
  vaultCredentialSummariesForWorkspace,
  vaultCredentialSummaryCacheKey,
  vaultCredentialSummaryPendingIds,
  vaultCredentialSummaryPresentation,
} from './model';

const MAX_CONCURRENT_SUMMARY_REQUESTS = 4;

type ListVaultCredentials = (
  vaultId: string,
  workspaceId: string,
) => Promise<{ data?: VaultCredentialApiResponse[] | null }>;

type SummaryScheduler = {
  sessionId: number;
  workspaceId: string;
  enabled: boolean;
  listCredentials: ListVaultCredentials;
  msg: I18nMsg;
  activeCount: number;
  inFlight: Map<string, number>;
  queued: Set<string>;
  queue: string[];
  unmounted: boolean;
};

function patchSummaryCache(
  current: VaultCredentialSummaryCache,
  workspaceId: string,
  patch: Record<string, VaultCredentialSummaryLoadState>,
): VaultCredentialSummaryCache {
  const base = current.workspaceId === workspaceId ? current.summaries : {};
  return {
    workspaceId,
    summaries: { ...base, ...patch },
  };
}

function createSummaryScheduler(
  workspaceId: string,
  enabled: boolean,
  listCredentials: ListVaultCredentials,
  msg: I18nMsg,
): SummaryScheduler {
  return {
    sessionId: 0,
    workspaceId,
    enabled,
    listCredentials,
    msg,
    activeCount: 0,
    inFlight: new Map(),
    queued: new Set(),
    queue: [],
    unmounted: false,
  };
}

function flightKeyFor(workspaceId: string, vaultId: string): string {
  return `${workspaceId}\0${vaultId}`;
}

function activeInFlightIdsForSession(scheduler: SummaryScheduler): Set<string> {
  const prefix = `${scheduler.workspaceId}\0`;
  const ids = new Set<string>();
  for (const [key, sessionId] of scheduler.inFlight) {
    if (sessionId === scheduler.sessionId && key.startsWith(prefix)) {
      ids.add(key.slice(prefix.length));
    }
  }
  return ids;
}

function resetSchedulerSession(
  scheduler: SummaryScheduler,
  workspaceId: string,
  enabled: boolean,
  listCredentials: ListVaultCredentials,
) {
  scheduler.sessionId += 1;
  scheduler.workspaceId = workspaceId;
  scheduler.enabled = enabled;
  scheduler.listCredentials = listCredentials;
  scheduler.queue.length = 0;
  scheduler.queued.clear();
}

function pumpSummaryScheduler(
  scheduler: SummaryScheduler,
  setCache: Dispatch<SetStateAction<VaultCredentialSummaryCache>>,
) {
  while (
    !scheduler.unmounted &&
    scheduler.enabled &&
    scheduler.activeCount < MAX_CONCURRENT_SUMMARY_REQUESTS &&
    scheduler.queue.length > 0
  ) {
    const nextId = scheduler.queue.shift();
    if (!nextId) continue;
    scheduler.queued.delete(nextId);
    const runSession = scheduler.sessionId;
    const runWorkspace = scheduler.workspaceId;
    const runFetch = scheduler.listCredentials;
    const key = flightKeyFor(runWorkspace, nextId);
    if (scheduler.inFlight.get(key) === runSession) continue;

    scheduler.inFlight.set(key, runSession);
    scheduler.activeCount += 1;

    void runFetch(nextId, runWorkspace)
      .then((page) => {
        if (scheduler.unmounted || scheduler.sessionId !== runSession) return;
        const names = vaultCredentialNames(page.data ?? [], scheduler.msg);
        setCache((current) => patchSummaryCache(current, runWorkspace, { [nextId]: { status: 'ready', names } }));
      })
      .catch(() => {
        if (scheduler.unmounted || scheduler.sessionId !== runSession) return;
        setCache((current) => patchSummaryCache(current, runWorkspace, { [nextId]: { status: 'error', names: [] } }));
      })
      .finally(() => {
        if (scheduler.inFlight.get(key) === runSession) {
          scheduler.inFlight.delete(key);
        }
        scheduler.activeCount -= 1;
        pumpSummaryScheduler(scheduler, setCache);
      });
  }
}

export function useVaultCredentialSummaries({
  workspaceId,
  vaultIds,
  enabled,
  msg,
  listCredentials = listVaultCredentials,
}: {
  workspaceId: string;
  vaultIds: string[];
  enabled: boolean;
  msg: I18nMsg;
  listCredentials?: ListVaultCredentials;
}): {
  presentationFor: (vaultId: string, loadingLabel: string) => { trailing: string; detail: string };
} {
  const [cache, setCache] = useState<VaultCredentialSummaryCache>(() => ({
    workspaceId,
    summaries: {},
  }));
  const activeSummaries = vaultCredentialSummariesForWorkspace(cache, workspaceId);
  const summariesRef = useRef(activeSummaries);
  summariesRef.current = activeSummaries;
  const schedulerRef = useRef<SummaryScheduler | null>(null);
  if (!schedulerRef.current) {
    schedulerRef.current = createSummaryScheduler(workspaceId, enabled, listCredentials, msg);
  }
  schedulerRef.current.msg = msg;
  const vaultIdsKey = vaultCredentialSummaryCacheKey(vaultIds);

  useEffect(() => {
    const scheduler = schedulerRef.current!;
    scheduler.unmounted = false;
    return () => {
      scheduler.unmounted = true;
      scheduler.sessionId += 1;
      scheduler.queue.length = 0;
      scheduler.queued.clear();
    };
  }, []);

  useEffect(() => {
    const scheduler = schedulerRef.current!;
    const sessionChanged =
      scheduler.workspaceId !== workspaceId ||
      scheduler.enabled !== enabled ||
      scheduler.listCredentials !== listCredentials;

    if (sessionChanged) {
      resetSchedulerSession(scheduler, workspaceId, enabled, listCredentials);
    }

    setCache((current) => (current.workspaceId === workspaceId ? current : { workspaceId, summaries: {} }));

    if (!enabled || !vaultIdsKey) {
      return;
    }

    const ids = vaultIdsKey.split('\0');
    const inFlightIds = activeInFlightIdsForSession(scheduler);
    const pendingIds = vaultCredentialSummaryPendingIds(ids, summariesRef.current, inFlightIds);
    const loadingPatch: Record<string, VaultCredentialSummaryLoadState> = {};

    for (const vaultId of pendingIds) {
      if (scheduler.queued.has(vaultId)) continue;
      scheduler.queued.add(vaultId);
      scheduler.queue.push(vaultId);
      loadingPatch[vaultId] = { status: 'loading', names: summariesRef.current[vaultId]?.names ?? [] };
    }

    if (Object.keys(loadingPatch).length > 0) {
      setCache((current) => patchSummaryCache(current, workspaceId, loadingPatch));
    }

    pumpSummaryScheduler(scheduler, setCache);
  }, [enabled, listCredentials, vaultIdsKey, workspaceId]);

  return {
    presentationFor: (vaultId, loadingLabel) =>
      vaultCredentialSummaryPresentation(activeSummaries[vaultId], loadingLabel, msg),
  };
}
