import '@xterm/xterm/css/xterm.css';
import { useEffect, useRef } from 'react';
import { FitAddon } from '@xterm/addon-fit';
import { Terminal } from '@xterm/xterm';
import type { ApiError } from '../../../shared/api/client';
import { createEnvironmentTerminalSession, type TerminalSessionMode } from './data';
import {
  parseTerminalControl,
  resizeMessage,
  terminalCloseNotice,
  terminalSocketUrl,
  type TerminalSessionInfo,
  type TerminalState,
} from './terminal';

const FONT_FAMILY = 'Menlo, "SF Mono", Consolas, "DejaVu Sans Mono", ui-monospace, monospace';
const FONT_SIZE = 13;
const encoder = new TextEncoder();

export type TerminalNotices = { failed: string; closed: string };

export type TerminalActionsHandle = {
  clear: () => void;
  focus: () => void;
  fit: () => void;
};

type TerminalCallbacks = {
  notices: TerminalNotices;
  onStateChange: (state: TerminalState) => void;
  onSessionChange: (update: (current: TerminalSessionInfo) => TerminalSessionInfo) => void;
  onOutput: () => void;
};

function readTerminalTheme(element: HTMLElement) {
  const styles = getComputedStyle(element);
  const token = (name: string) => styles.getPropertyValue(name).trim() || undefined;
  return {
    background: token('--sand-1'),
    foreground: token('--sand-12'),
    cursor: token('--sand-12'),
    selectionBackground: token('--sand-a5'),
  };
}

function fitVisible(element: HTMLElement, fit: FitAddon) {
  if (element.clientWidth > 0 && element.clientHeight > 0) fit.fit();
}

function sessionErrorMessage(cause: unknown, fallback: string) {
  if (cause && typeof cause === 'object' && 'message' in cause && typeof (cause as ApiError).message === 'string') {
    const message = (cause as ApiError).message.trim();
    if (message) return message;
  }
  return fallback;
}

function connectTerminal(
  element: HTMLDivElement,
  target: {
    workspaceId: string;
    environmentId: string;
    mode: TerminalSessionMode;
    fresh?: boolean;
    draftConfig?: Record<string, unknown>;
  },
  callbacks: TerminalCallbacks,
  handleRef: { current: TerminalActionsHandle | null },
) {
  const terminal = new Terminal({
    cursorBlink: true,
    fontFamily: FONT_FAMILY,
    fontSize: FONT_SIZE,
    theme: readTerminalTheme(element),
  });
  const fit = new FitAddon();
  terminal.loadAddon(fit);
  terminal.open(element);
  fitVisible(element, fit);
  handleRef.current = {
    clear: () => terminal.clear(),
    focus: () => terminal.focus(),
    fit: () => fitVisible(element, fit),
  };
  const controller = new AbortController();
  let disposed = false;
  let socket: WebSocket | null = null;
  let opened = false;
  let exited = false;
  let ready = false;
  callbacks.onStateChange('connecting');

  const input = terminal.onData((data) => {
    if (ready && socket?.readyState === WebSocket.OPEN) socket.send(encoder.encode(data));
  });
  const resize = terminal.onResize(({ cols, rows }) => {
    if (socket?.readyState === WebSocket.OPEN) socket.send(resizeMessage(cols, rows));
  });
  let fitFrame = 0;
  const observer = new ResizeObserver(() => {
    if (fitFrame) return;
    fitFrame = window.requestAnimationFrame(() => {
      fitFrame = 0;
      fitVisible(element, fit);
    });
  });
  observer.observe(element);

  void createEnvironmentTerminalSession(
    target.workspaceId,
    target.environmentId,
    {
      mode: target.mode,
      ...(target.fresh ? { fresh: true } : {}),
      ...(target.mode === 'live' && target.draftConfig ? { draft_config: target.draftConfig } : {}),
    },
    controller.signal,
  )
    .then((ticket) => {
      if (disposed) return;
      const ws = new WebSocket(
        terminalSocketUrl(
          window.location,
          target.workspaceId,
          target.environmentId,
          { cols: terminal.cols, rows: terminal.rows },
          ticket.ticket,
        ),
      );
      socket = ws;
      ws.binaryType = 'arraybuffer';
      ws.onopen = () => {
        opened = true;
        callbacks.onStateChange('preparing');
        fitVisible(element, fit);
        ws.send(resizeMessage(terminal.cols, terminal.rows));
      };
      ws.onmessage = (event) => {
        if (typeof event.data !== 'string') {
          if (ready) callbacks.onOutput();
          terminal.write(new Uint8Array(event.data as ArrayBuffer));
          return;
        }
        const control = parseTerminalControl(event.data);
        if (!control) return;
        if (control.type === 'exit') {
          exited = true;
          callbacks.onStateChange('closed');
          return;
        }
        if (control.type === 'status') {
          callbacks.onSessionChange((current) => ({
            mode: control.mode ?? current.mode,
            phase: control.phase,
            template: control.template ?? current.template,
            templateSource: control.template_source ?? current.templateSource,
            sandboxId: control.sandbox_id ?? current.sandboxId,
            reattached: control.reattached ?? current.reattached,
            configChanged: control.config_changed ?? current.configChanged,
          }));
          if (control.phase === 'ready') {
            ready = true;
            callbacks.onStateChange('open');
            fitVisible(element, fit);
            terminal.focus();
          } else {
            callbacks.onStateChange('preparing');
          }
        }
      };
      ws.onclose = (event) => {
        const notice = terminalCloseNotice(opened, exited, event.code);
        if (notice) terminal.write(`\r\n\x1b[31m${callbacks.notices[notice]}\x1b[0m\r\n`);
        callbacks.onStateChange('closed');
      };
    })
    .catch((cause) => {
      if (disposed || controller.signal.aborted) return;
      terminal.write(`\x1b[31m${sessionErrorMessage(cause, callbacks.notices.failed)}\x1b[0m\r\n`);
      callbacks.onStateChange('closed');
    });

  return () => {
    disposed = true;
    controller.abort();
    handleRef.current = null;
    if (socket) {
      socket.onopen = null;
      socket.onmessage = null;
      socket.onclose = null;
      socket.close();
    }
    if (fitFrame) window.cancelAnimationFrame(fitFrame);
    observer.disconnect();
    input.dispose();
    resize.dispose();
    terminal.dispose();
  };
}

export default function EnvironmentTerminalView({
  workspaceId,
  environmentId,
  mode,
  fresh,
  visible,
  draftConfig,
  notices,
  actionsRef,
  onStateChange,
  onSessionChange,
  onOutput,
}: {
  workspaceId: string;
  environmentId: string;
  mode: TerminalSessionMode;
  fresh?: boolean;
  visible: boolean;
  draftConfig?: Record<string, unknown>;
  notices: TerminalNotices;
  actionsRef: { current: TerminalActionsHandle | null };
  onStateChange: (state: TerminalState) => void;
  onSessionChange: (update: (current: TerminalSessionInfo) => TerminalSessionInfo) => void;
  onOutput: () => void;
}) {
  const container = useRef<HTMLDivElement>(null);
  const callbacksRef = useRef<TerminalCallbacks>({ notices, onStateChange, onSessionChange, onOutput });
  const draftRef = useRef(draftConfig);
  useEffect(() => {
    callbacksRef.current = { notices, onStateChange, onSessionChange, onOutput };
  }, [notices, onStateChange, onSessionChange, onOutput]);
  useEffect(() => {
    draftRef.current = draftConfig;
  }, [draftConfig]);
  useEffect(
    () =>
      connectTerminal(
        container.current!,
        { workspaceId, environmentId, mode, fresh, draftConfig: draftRef.current },
        {
          get notices() {
            return callbacksRef.current.notices;
          },
          onStateChange: (state) => callbacksRef.current.onStateChange(state),
          onSessionChange: (update) => callbacksRef.current.onSessionChange(update),
          onOutput: () => callbacksRef.current.onOutput(),
        },
        actionsRef,
      ),
    [workspaceId, environmentId, mode, fresh, actionsRef],
  );
  useEffect(() => {
    if (!visible) return;
    const frame = window.requestAnimationFrame(() => {
      actionsRef.current?.fit();
      actionsRef.current?.focus();
    });
    return () => window.cancelAnimationFrame(frame);
  }, [visible, actionsRef]);
  return <div ref={container} className="h-full min-h-0 w-full overflow-hidden bg-[var(--sand-1)] px-3 py-2" />;
}
