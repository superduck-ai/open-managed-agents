import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import {
  managedSectionLoaders,
  preloadRouteForHref,
  resetRoutePreloadCacheForTest,
  routeModuleLoaders,
  scheduleIdleSidebarPrefetch,
} from './route-preload';

afterEach(() => {
  resetRoutePreloadCacheForTest();
});

describe('route chunk preloading on hover, focus, and idle', () => {
  test('maps workspace and settings hrefs to matching lazy loaders including ManagedResources and deduplicates repeated prefetches', () => {
    const dashboardSpy = spyOn(routeModuleLoaders, 'dashboard').mockResolvedValue({} as never);
    const managedSpy = spyOn(routeModuleLoaders, 'managedAgents').mockResolvedValue({} as never);
    const resourcesSpy = spyOn(managedSectionLoaders, 'managedResources').mockResolvedValue({} as never);
    const entitiesSpy = spyOn(managedSectionLoaders, 'entities').mockResolvedValue({} as never);
    const agentsListSpy = spyOn(managedSectionLoaders, 'agentsList').mockResolvedValue({} as never);
    const environmentsSpy = spyOn(managedSectionLoaders, 'environments').mockResolvedValue({} as never);
    const quickstartSpy = spyOn(managedSectionLoaders, 'quickstart').mockResolvedValue({} as never);
    const analyticsSpy = spyOn(routeModuleLoaders, 'analytics').mockResolvedValue({} as never);
    const settingsSpy = spyOn(routeModuleLoaders, 'organizationSettings').mockResolvedValue({} as never);
    const workbenchSpy = spyOn(routeModuleLoaders, 'workbench').mockResolvedValue({} as never);
    try {
      preloadRouteForHref('/dashboard');
      preloadRouteForHref('/workspaces/ws_1/dashboard');
      expect(dashboardSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workspaces/ws_1/agents');
      preloadRouteForHref('/workspaces/ws_1/sessions');
      preloadRouteForHref('/workspaces/ws_1/deployments');
      preloadRouteForHref('/workspaces/ws_1/environments');
      preloadRouteForHref('/workspaces/ws_1/agent-quickstart');
      preloadRouteForHref('/workspaces/ws_1/sessions');
      expect(managedSpy).toHaveBeenCalledTimes(1);
      expect(resourcesSpy).toHaveBeenCalledTimes(1);
      expect(entitiesSpy).toHaveBeenCalledTimes(1);
      expect(agentsListSpy).toHaveBeenCalledTimes(1);
      expect(environmentsSpy).toHaveBeenCalledTimes(1);
      expect(quickstartSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workspaces/ws_1/usage');
      expect(analyticsSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/settings/members');
      expect(settingsSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workbench');
      expect(workbenchSpy).toHaveBeenCalledTimes(1);
    } finally {
      dashboardSpy.mockRestore();
      managedSpy.mockRestore();
      resourcesSpy.mockRestore();
      entitiesSpy.mockRestore();
      agentsListSpy.mockRestore();
      environmentsSpy.mockRestore();
      quickstartSpy.mockRestore();
      analyticsSpy.mockRestore();
      settingsSpy.mockRestore();
      workbenchSpy.mockRestore();
    }
  });

  test('idle prefetch waits for page load and settle timer, staggers core sidebar routes one by one, respects saveData, and cleans up on unmount', async () => {
    const managedSpy = spyOn(routeModuleLoaders, 'managedAgents').mockResolvedValue({} as never);
    const resourcesSpy = spyOn(managedSectionLoaders, 'managedResources').mockResolvedValue({} as never);
    const entitiesSpy = spyOn(managedSectionLoaders, 'entities').mockResolvedValue({} as never);
    const agentsListSpy = spyOn(managedSectionLoaders, 'agentsList').mockResolvedValue({} as never);
    const environmentsSpy = spyOn(managedSectionLoaders, 'environments').mockResolvedValue({} as never);
    const quickstartSpy = spyOn(managedSectionLoaders, 'quickstart').mockResolvedValue({} as never);
    const originalConnection = Object.getOwnPropertyDescriptor(navigator, 'connection');
    const originalReadyState = Object.getOwnPropertyDescriptor(document, 'readyState');
    try {
      Object.defineProperty(navigator, 'connection', {
        value: { saveData: true },
        configurable: true,
      });
      const cancelSaveData = scheduleIdleSidebarPrefetch({
        settleDelayMs: 5,
        staggerDelayMs: 5,
        waitForLoad: false,
      });
      await new Promise((resolve) => setTimeout(resolve, 40));
      expect(managedSpy).not.toHaveBeenCalled();
      cancelSaveData();

      Object.defineProperty(navigator, 'connection', {
        value: { saveData: false, effectiveType: '4g' },
        configurable: true,
      });

      Object.defineProperty(document, 'readyState', {
        value: 'loading',
        configurable: true,
      });
      const cancelWaitingForLoad = scheduleIdleSidebarPrefetch({
        settleDelayMs: 10,
        staggerDelayMs: 10,
        waitForLoad: true,
      });
      await new Promise((resolve) => setTimeout(resolve, 35));
      expect(managedSpy).not.toHaveBeenCalled();
      cancelWaitingForLoad();

      Object.defineProperty(document, 'readyState', {
        value: 'complete',
        configurable: true,
      });
      const cancelBeforeSettle = scheduleIdleSidebarPrefetch({
        settleDelayMs: 50,
        staggerDelayMs: 10,
        waitForLoad: true,
      });
      cancelBeforeSettle();
      await new Promise((resolve) => setTimeout(resolve, 70));
      expect(managedSpy).not.toHaveBeenCalled();

      const cancelMidStagger = scheduleIdleSidebarPrefetch({
        settleDelayMs: 15,
        staggerDelayMs: 45,
        waitForLoad: true,
      });
      await new Promise((resolve) => setTimeout(resolve, 30));
      expect(quickstartSpy).toHaveBeenCalledTimes(1);
      expect(entitiesSpy).not.toHaveBeenCalled();
      expect(agentsListSpy).not.toHaveBeenCalled();
      expect(environmentsSpy).not.toHaveBeenCalled();
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(entitiesSpy).toHaveBeenCalledTimes(1);
      expect(agentsListSpy).not.toHaveBeenCalled();
      cancelMidStagger();
      await new Promise((resolve) => setTimeout(resolve, 80));
      expect(agentsListSpy).not.toHaveBeenCalled();
    } finally {
      if (originalConnection) {
        Object.defineProperty(navigator, 'connection', originalConnection);
      } else {
        Reflect.deleteProperty(navigator, 'connection');
      }
      if (originalReadyState) {
        Object.defineProperty(document, 'readyState', originalReadyState);
      } else {
        Reflect.deleteProperty(document, 'readyState');
      }
      managedSpy.mockRestore();
      resourcesSpy.mockRestore();
      entitiesSpy.mockRestore();
      agentsListSpy.mockRestore();
      environmentsSpy.mockRestore();
      quickstartSpy.mockRestore();
    }
  });

  test('idle prefetch warms all five core sidebar routes across staggered idle turns', async () => {
    const managedSpy = spyOn(routeModuleLoaders, 'managedAgents').mockResolvedValue({} as never);
    const resourcesSpy = spyOn(managedSectionLoaders, 'managedResources').mockResolvedValue({} as never);
    const entitiesSpy = spyOn(managedSectionLoaders, 'entities').mockResolvedValue({} as never);
    const agentsListSpy = spyOn(managedSectionLoaders, 'agentsList').mockResolvedValue({} as never);
    const environmentsSpy = spyOn(managedSectionLoaders, 'environments').mockResolvedValue({} as never);
    const quickstartSpy = spyOn(managedSectionLoaders, 'quickstart').mockResolvedValue({} as never);
    const originalConnection = Object.getOwnPropertyDescriptor(navigator, 'connection');
    try {
      Object.defineProperty(navigator, 'connection', {
        value: { saveData: false, effectiveType: '4g' },
        configurable: true,
      });
      const cancelComplete = scheduleIdleSidebarPrefetch({
        settleDelayMs: 5,
        staggerDelayMs: 5,
        waitForLoad: false,
      });
      await new Promise((resolve) => setTimeout(resolve, 120));
      expect(managedSpy).toHaveBeenCalledTimes(1);
      expect(resourcesSpy).toHaveBeenCalledTimes(1);
      expect(entitiesSpy).toHaveBeenCalledTimes(1);
      expect(agentsListSpy).toHaveBeenCalledTimes(1);
      expect(environmentsSpy).toHaveBeenCalledTimes(1);
      expect(quickstartSpy).toHaveBeenCalledTimes(1);
      cancelComplete();
    } finally {
      if (originalConnection) {
        Object.defineProperty(navigator, 'connection', originalConnection);
      } else {
        Reflect.deleteProperty(navigator, 'connection');
      }
      managedSpy.mockRestore();
      resourcesSpy.mockRestore();
      entitiesSpy.mockRestore();
      agentsListSpy.mockRestore();
      environmentsSpy.mockRestore();
      quickstartSpy.mockRestore();
    }
  });
});
