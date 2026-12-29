import { afterEach, describe, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../test/setup';
import {
  isInternalSpaHref,
  navigateSpa,
  registerSpaNavigator,
  registerSpaPreloader,
  resolveInternalSpaHref,
} from './spa-navigation';
import { ButtonLink } from '../ui/button';
import { BreadcrumbLink } from '../ui/breadcrumb';
import { DataTableResourceLink } from '../ui/data-table-interactions';

const { cleanup, fireEvent, render, screen } = await import('@testing-library/react');

afterEach(() => {
  cleanup();
  registerSpaNavigator(null);
  registerSpaPreloader(null);
});

describe('spa-navigation invariants', () => {
  test('classifies internal SPA routes vs external, backend, and special links accurately', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    expect(isInternalSpaHref('/workspaces/ws_1/agents')).toBe(true);
    expect(isInternalSpaHref('/settings/workspaces?tab=keys#top')).toBe(true);
    expect(isInternalSpaHref('https://oma.duck.ai/workspaces/ws_1/sessions')).toBe(true);
    expect(resolveInternalSpaHref('https://oma.duck.ai/workspaces/ws_1/sessions?page=2')).toBe(
      '/workspaces/ws_1/sessions?page=2',
    );

    expect(isInternalSpaHref('https://docs.external.example/guide')).toBe(false);
    expect(isInternalSpaHref('mailto:support@example.com')).toBe(false);
    expect(isInternalSpaHref('tel:+15551234567')).toBe(false);
    expect(isInternalSpaHref('#section-1')).toBe(false);
    expect(isInternalSpaHref('//other.example/path')).toBe(false);
    expect(isInternalSpaHref('/api/files/file_1/content')).toBe(false);
    expect(isInternalSpaHref('/v1/files/file_1/content')).toBe(false);
    expect(isInternalSpaHref('/auth/oauth/start')).toBe(false);
    expect(isInternalSpaHref('/oauth/callback')).toBe(false);
  });

  test('intercepts plain clicks on internal ButtonLink, BreadcrumbLink, and DataTableResourceLink without document reload', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const navigator = mock(() => undefined);
    const preloader = mock(() => undefined);
    registerSpaNavigator(navigator);
    registerSpaPreloader(preloader);

    render(
      <div>
        <ButtonLink href="/workspaces/ws_1/agents">Agents</ButtonLink>
        <BreadcrumbLink href="/workspaces/ws_1/sessions">Sessions</BreadcrumbLink>
        <DataTableResourceLink href="/workspaces/ws_1/deployments/dep_1">Deployment</DataTableResourceLink>
        <ButtonLink href="https://docs.example.test/start" target="_blank" rel="noreferrer">
          Docs
        </ButtonLink>
        <ButtonLink href="/api/files/f1/download" download>
          Download
        </ButtonLink>
        <ButtonLink href="/workspaces/ws_1/agents" download="">
          Export Empty Download
        </ButtonLink>
      </div>,
    );

    const agentsLink = screen.getByRole('link', { name: 'Agents' });
    fireEvent.mouseEnter(agentsLink);
    expect(preloader).toHaveBeenCalledWith('/workspaces/ws_1/agents');

    const agentsClick = new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
    agentsLink.dispatchEvent(agentsClick);
    expect(agentsClick.defaultPrevented).toBe(true);
    expect(navigator).toHaveBeenCalledWith('/workspaces/ws_1/agents', { target: undefined, download: undefined });

    fireEvent.click(screen.getByRole('link', { name: 'Sessions' }));
    expect(navigator).toHaveBeenCalledWith('/workspaces/ws_1/sessions', { target: undefined, download: undefined });

    fireEvent.click(screen.getByRole('link', { name: 'Deployment' }));
    expect(navigator).toHaveBeenCalledWith('/workspaces/ws_1/deployments/dep_1', {
      target: undefined,
      download: undefined,
    });

    const modifierClick = new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0, metaKey: true });
    agentsLink.dispatchEvent(modifierClick);
    expect(modifierClick.defaultPrevented).toBe(false);

    const docsClick = new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
    screen.getByRole('link', { name: 'Docs' }).dispatchEvent(docsClick);
    expect(docsClick.defaultPrevented).toBe(false);

    const downloadClick = new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
    screen.getByRole('link', { name: 'Download' }).dispatchEvent(downloadClick);
    expect(downloadClick.defaultPrevented).toBe(false);

    const emptyDownloadLink = screen.getByRole('link', { name: 'Export Empty Download' });
    fireEvent.mouseEnter(emptyDownloadLink);
    const emptyDownloadClick = new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 });
    emptyDownloadLink.dispatchEvent(emptyDownloadClick);
    expect(emptyDownloadClick.defaultPrevented).toBe(false);
    expect(preloader).toHaveBeenCalledTimes(1);

    expect(navigator).toHaveBeenCalledTimes(3);
  });

  test('navigateSpa routes internal paths via registered navigator', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const navigator = mock(() => undefined);
    registerSpaNavigator(navigator);
    navigateSpa('/settings/llm', { replace: true });
    expect(navigator).toHaveBeenCalledWith('/settings/llm', { replace: true });
  });
});
