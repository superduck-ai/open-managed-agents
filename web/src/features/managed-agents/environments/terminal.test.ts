import { afterEach, expect, test } from 'bun:test';
import { setConsoleRequestContext } from '../../../shared/api/client';
import { parseTerminalControl, resizeMessage, terminalCloseNotice, terminalSocketUrl } from './terminal';

afterEach(() => setConsoleRequestContext({}));

test('terminal sockets use the console route with the page scheme and initial size', () => {
  setConsoleRequestContext({ organizationUuid: 'org/1' });
  expect(
    terminalSocketUrl({ protocol: 'https:', host: 'oma.example.com' }, 'ws 1', 'env_a', { cols: 120, rows: 40 }),
  ).toBe(
    'wss://oma.example.com/api/console/organizations/org%2F1/workspaces/ws%201/environments/env_a/terminal?cols=120&rows=40&organization_uuid=org%2F1',
  );
  expect(
    terminalSocketUrl({ protocol: 'http:', host: 'localhost:5173' }, 'w', 'e', { cols: 80, rows: 24 }, 'tkt-42'),
  ).toBe(
    'ws://localhost:5173/api/console/organizations/org%2F1/workspaces/w/environments/e/terminal?cols=80&rows=24&ticket=tkt-42&organization_uuid=org%2F1',
  );
});

test('only well-formed exit and status frames are treated as control messages', () => {
  expect(parseTerminalControl('{"type":"exit","code":3}')).toEqual({ type: 'exit', code: 3 });
  expect(parseTerminalControl('{"type":"exit"}')).toBeNull();
  expect(
    parseTerminalControl(
      '{"type":"status","mode":"live","phase":"ready","template":"tpl-1","template_source":"previous","sandbox_id":"sbx-1","reattached":true,"config_changed":true}',
    ),
  ).toEqual({
    type: 'status',
    mode: 'live',
    phase: 'ready',
    template: 'tpl-1',
    template_source: 'previous',
    sandbox_id: 'sbx-1',
    reattached: true,
    config_changed: true,
  });
  expect(parseTerminalControl('{"type":"status","mode":"other","phase":"creating"}')).toEqual({
    type: 'status',
    mode: undefined,
    phase: 'creating',
    template: undefined,
    template_source: undefined,
    sandbox_id: undefined,
  });
  expect(parseTerminalControl('{"type":"status","phase":"bogus"}')).toBeNull();
  expect(parseTerminalControl('not json')).toBeNull();
  expect(JSON.parse(resizeMessage(100, 30))).toEqual({ type: 'resize', cols: 100, rows: 30 });
});

test('the socket carries no organization selector when the console has none', () => {
  setConsoleRequestContext({});
  expect(terminalSocketUrl({ protocol: 'http:', host: 'h' }, 'w', 'e', { cols: 1, rows: 1 })).not.toContain(
    'organization_uuid',
  );
});

test('only unexpected closes explain themselves in the terminal', () => {
  expect(terminalCloseNotice(false, false, 1006)).toBe('failed');
  expect(terminalCloseNotice(true, false, 1006)).toBe('closed');
  expect(terminalCloseNotice(true, false, 1000)).toBeNull();
  expect(terminalCloseNotice(true, true, 1006)).toBeNull();
});
