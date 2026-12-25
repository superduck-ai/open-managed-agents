import { getConsoleRequestContext } from '../../../shared/api/client';
import { environmentConsolePath, type TerminalSessionMode } from './data';

export type TerminalState = 'connecting' | 'preparing' | 'open' | 'closed';

export type TerminalPhase = 'connecting' | 'creating' | 'configuring' | 'installing' | 'opening' | 'ready';

export type TerminalTemplateSource = 'current' | 'previous' | 'default' | '';

export type TerminalSessionInfo = {
  mode: TerminalSessionMode;
  phase: TerminalPhase;
  template: string;
  templateSource: TerminalTemplateSource;
  sandboxId: string;
  reattached: boolean;
  configChanged: boolean;
};

export type TerminalControl =
  | { type: 'exit'; code: number }
  | { type: 'resize'; cols: number; rows: number }
  | {
      type: 'status';
      mode?: TerminalSessionMode;
      phase: TerminalPhase;
      template?: string;
      template_source?: TerminalTemplateSource;
      sandbox_id?: string;
      reattached?: boolean;
      config_changed?: boolean;
    };

const VALID_PHASES = new Set<TerminalPhase>(['creating', 'configuring', 'installing', 'opening', 'ready']);
const VALID_SOURCES = new Set<TerminalTemplateSource>(['current', 'previous', 'default']);
const VALID_MODES = new Set<TerminalSessionMode>(['template', 'live']);

export function initialTerminalInfo(mode: TerminalSessionMode): TerminalSessionInfo {
  return {
    mode,
    phase: 'connecting',
    template: '',
    templateSource: '',
    sandboxId: '',
    reattached: false,
    configChanged: false,
  };
}

export function terminalSocketUrl(
  location: Pick<Location, 'protocol' | 'host'>,
  workspaceId: string,
  environmentId: string,
  size: { cols: number; rows: number },
  ticket?: string,
) {
  const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const path = environmentConsolePath(workspaceId, `/${encodeURIComponent(environmentId)}/terminal`);
  const query = new URLSearchParams({ cols: String(size.cols), rows: String(size.rows) });
  if (ticket) query.set('ticket', ticket);
  const organization = getConsoleRequestContext().organizationUuid;
  if (organization) query.set('organization_uuid', organization);
  return `${scheme}//${location.host}${path}?${query}`;
}

export function resizeMessage(cols: number, rows: number) {
  return JSON.stringify({ type: 'resize', cols, rows } satisfies TerminalControl);
}

export function parseTerminalControl(data: string): TerminalControl | null {
  try {
    const value = JSON.parse(data) as Partial<TerminalControl>;
    if (value.type === 'exit' && typeof value.code === 'number') {
      return { type: 'exit', code: value.code };
    }
    if (value.type === 'status' && typeof value.phase === 'string' && VALID_PHASES.has(value.phase as TerminalPhase)) {
      const source =
        typeof value.template_source === 'string' && VALID_SOURCES.has(value.template_source as TerminalTemplateSource)
          ? (value.template_source as TerminalTemplateSource)
          : undefined;
      const mode =
        typeof value.mode === 'string' && VALID_MODES.has(value.mode as TerminalSessionMode)
          ? (value.mode as TerminalSessionMode)
          : undefined;
      return {
        type: 'status',
        mode,
        phase: value.phase as TerminalPhase,
        template: typeof value.template === 'string' ? value.template : undefined,
        template_source: source,
        sandbox_id: typeof value.sandbox_id === 'string' ? value.sandbox_id : undefined,
        reattached: value.reattached === true ? true : undefined,
        config_changed: value.config_changed === true ? true : undefined,
      };
    }
    return null;
  } catch {
    return null;
  }
}

export function terminalCloseNotice(opened: boolean, exited: boolean, code: number) {
  if (exited || (opened && code === 1000)) return null;
  return opened ? 'closed' : 'failed';
}
