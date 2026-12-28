import { afterEach, describe, expect, mock, test } from 'bun:test';

import { resetTestDom } from '../../../test/setup';

const testingLibrary = await import('@testing-library/react');
const { act, cleanup, renderHook, waitFor } = testingLibrary;

import { type I18nMsg } from '../types';
import { useVaultCredentialSummaries } from './use-vault-credential-summaries';

const msgFallback: I18nMsg = ((_key, fallback) => fallback) as I18nMsg;

afterEach(() => {
  cleanup();
});

describe('useVaultCredentialSummaries', () => {
  test('recovers when an in-flight load is cancelled by a dependency change', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    let releaseFirst: (() => void) | undefined;
    const firstGate = new Promise<void>((resolve) => {
      releaseFirst = resolve;
    });
    const listCredentials = mock(async (vaultId: string) => {
      if (vaultId === 'vlt_a') {
        await firstGate;
      }
      return {
        data: [
          {
            id: `vcrd_${vaultId}`,
            type: 'vault_credential' as const,
            vault_id: vaultId,
            display_name: `Name ${vaultId}`,
            auth: { type: 'static_bearer' },
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            archived_at: null,
          },
        ],
      };
    });

    const { result, rerender } = renderHook(
      ({ workspaceId }) =>
        useVaultCredentialSummaries({
          workspaceId,
          vaultIds: ['vlt_a'],
          enabled: true,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { workspaceId: 'ws_1' } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Loading...');
    });

    rerender({ workspaceId: 'ws_2' });
    releaseFirst?.();

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Name vlt_a');
    });
    expect(listCredentials.mock.calls.length).toBeGreaterThanOrEqual(2);
  });

  test('does not restart loads when vaultIds only change order', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    const listCredentials = mock(async (vaultId: string) => ({
      data: [
        {
          id: `vcrd_${vaultId}`,
          type: 'vault_credential' as const,
          vault_id: vaultId,
          display_name: vaultId,
          auth: { type: 'static_bearer' },
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          archived_at: null,
        },
      ],
    }));

    const { result, rerender } = renderHook(
      ({ vaultIds }) =>
        useVaultCredentialSummaries({
          workspaceId: 'ws_1',
          vaultIds,
          enabled: true,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { vaultIds: ['vlt_b', 'vlt_a'] } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('vlt_a');
      expect(result.current.presentationFor('vlt_b', 'Loading...').trailing).toBe('vlt_b');
    });
    const callsAfterFirstLoad = listCredentials.mock.calls.length;

    await act(async () => {
      rerender({ vaultIds: ['vlt_a', 'vlt_b'] });
    });

    expect(listCredentials.mock.calls.length).toBe(callsAfterFirstLoad);
    expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('vlt_a');
  });

  test('keeps in-flight loads alive when vaultIds only change order', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    let releaseFetch: (() => void) | undefined;
    const fetchGate = new Promise<void>((resolve) => {
      releaseFetch = resolve;
    });
    const listCredentials = mock(async (vaultId: string) => {
      await fetchGate;
      return {
        data: [
          {
            id: `vcrd_${vaultId}`,
            type: 'vault_credential' as const,
            vault_id: vaultId,
            display_name: vaultId,
            auth: { type: 'static_bearer' },
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            archived_at: null,
          },
        ],
      };
    });

    const { result, rerender } = renderHook(
      ({ vaultIds }) =>
        useVaultCredentialSummaries({
          workspaceId: 'ws_1',
          vaultIds,
          enabled: true,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { vaultIds: ['vlt_b', 'vlt_a'] } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Loading...');
    });
    expect(listCredentials.mock.calls.length).toBe(2);

    await act(async () => {
      rerender({ vaultIds: ['vlt_a', 'vlt_b'] });
    });
    expect(listCredentials.mock.calls.length).toBe(2);

    releaseFetch?.();
    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('vlt_a');
      expect(result.current.presentationFor('vlt_b', 'Loading...').trailing).toBe('vlt_b');
    });
    expect(listCredentials.mock.calls.length).toBe(2);
  });

  test('retries loading summaries after the picker closes mid-fetch and reopens', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    let releaseFetch: (() => void) | undefined;
    const fetchGate = new Promise<void>((resolve) => {
      releaseFetch = resolve;
    });
    const listCredentials = mock(async (vaultId: string) => {
      await fetchGate;
      return {
        data: [
          {
            id: `vcrd_${vaultId}`,
            type: 'vault_credential' as const,
            vault_id: vaultId,
            display_name: `Name ${vaultId}`,
            auth: { type: 'static_bearer' },
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            archived_at: null,
          },
        ],
      };
    });

    const { result, rerender } = renderHook(
      ({ enabled }) =>
        useVaultCredentialSummaries({
          workspaceId: 'ws_1',
          vaultIds: ['vlt_a'],
          enabled,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { enabled: true } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Loading...');
    });
    expect(listCredentials.mock.calls.length).toBe(1);

    await act(async () => {
      rerender({ enabled: false });
    });
    releaseFetch?.();

    await act(async () => {
      rerender({ enabled: true });
    });

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Name vlt_a');
    });
    expect(listCredentials.mock.calls.length).toBeGreaterThanOrEqual(2);
  });

  test('hides prior workspace names on the first render after a live workspace switch', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    const listCredentials = mock(async (vaultId: string, workspaceId: string) => ({
      data: [
        {
          id: `vcrd_${vaultId}`,
          type: 'vault_credential' as const,
          vault_id: vaultId,
          display_name: `${workspaceId}:${vaultId}`,
          auth: { type: 'static_bearer' },
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          archived_at: null,
        },
      ],
    }));

    const { result, rerender } = renderHook(
      ({ workspaceId }) =>
        useVaultCredentialSummaries({
          workspaceId,
          vaultIds: ['vlt_a'],
          enabled: true,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { workspaceId: 'ws_1' } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('ws_1:vlt_a');
    });

    rerender({ workspaceId: 'ws_2' });
    expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Loading...');

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('ws_2:vlt_a');
    });
  });

  test('does not leak closed-picker summaries across workspace switches', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    const listCredentials = mock(async (vaultId: string, workspaceId: string) => ({
      data: [
        {
          id: `vcrd_${vaultId}`,
          type: 'vault_credential' as const,
          vault_id: vaultId,
          display_name: `${workspaceId}:${vaultId}`,
          auth: { type: 'static_bearer' },
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
          archived_at: null,
        },
      ],
    }));

    const { result, rerender } = renderHook(
      ({ workspaceId, enabled }) =>
        useVaultCredentialSummaries({
          workspaceId,
          vaultIds: ['vlt_a'],
          enabled,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { workspaceId: 'ws_1', enabled: true } },
    );

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('ws_1:vlt_a');
    });

    await act(async () => {
      rerender({ workspaceId: 'ws_1', enabled: false });
    });
    await act(async () => {
      rerender({ workspaceId: 'ws_2', enabled: false });
    });
    expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('Loading...');

    await act(async () => {
      rerender({ workspaceId: 'ws_2', enabled: true });
    });

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).toBe('ws_2:vlt_a');
    });
    expect(result.current.presentationFor('vlt_a', 'Loading...').trailing).not.toBe('ws_1:vlt_a');
  });

  test('shares a single 4-slot queue across Load more without duplicating in-flight vaults', async () => {
    resetTestDom('https://oma.duck.ai/resources');
    const allVaultIds = Array.from({ length: 40 }, (_, idx) => `vlt_${String(idx + 1).padStart(2, '0')}`);
    const page1Ids = allVaultIds.slice(0, 20);
    const gates = new Map<string, () => void>();
    const requestCounts = new Map<string, number>();
    let activeRequests = 0;
    let peakConcurrency = 0;

    const listCredentials = mock(async (vaultId: string) => {
      requestCounts.set(vaultId, (requestCounts.get(vaultId) ?? 0) + 1);
      activeRequests += 1;
      peakConcurrency = Math.max(peakConcurrency, activeRequests);
      try {
        if (requestCounts.size <= 4 && !gates.has(vaultId)) {
          await new Promise<void>((resolve) => {
            gates.set(vaultId, resolve);
          });
        } else {
          await new Promise((resolve) => setTimeout(resolve, 2));
        }
        return {
          data: [
            {
              id: `vcrd_${vaultId}`,
              type: 'vault_credential' as const,
              vault_id: vaultId,
              display_name: `Token ${vaultId}`,
              auth: { type: 'static_bearer' },
              created_at: '2026-01-01T00:00:00Z',
              updated_at: '2026-01-01T00:00:00Z',
              archived_at: null,
            },
          ],
        };
      } finally {
        activeRequests -= 1;
      }
    });

    const { result, rerender } = renderHook(
      ({ vaultIds }) =>
        useVaultCredentialSummaries({
          workspaceId: 'ws_1',
          vaultIds,
          enabled: true,
          msg: msgFallback,
          listCredentials,
        }),
      { initialProps: { vaultIds: page1Ids } },
    );

    await waitFor(() => expect(gates.size).toBe(4));
    expect(activeRequests).toBe(4);
    expect(peakConcurrency).toBe(4);

    await act(async () => {
      rerender({ vaultIds: allVaultIds });
    });

    expect(activeRequests).toBe(4);
    expect(peakConcurrency).toBe(4);
    expect(listCredentials.mock.calls.length).toBe(4);

    for (const release of gates.values()) {
      release();
    }

    await waitFor(() => {
      expect(result.current.presentationFor('vlt_01', 'Loading...').trailing).toBe('Token vlt_01');
      expect(result.current.presentationFor('vlt_20', 'Loading...').trailing).toBe('Token vlt_20');
      expect(result.current.presentationFor('vlt_40', 'Loading...').trailing).toBe('Token vlt_40');
    });

    expect(peakConcurrency).toBeLessThanOrEqual(4);
    expect(listCredentials.mock.calls.length).toBe(40);
    for (const vaultId of allVaultIds) {
      expect(requestCounts.get(vaultId)).toBe(1);
    }
  });
});
