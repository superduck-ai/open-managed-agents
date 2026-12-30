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

  test('idle prefetch warms core sidebar routes, respects saveData, and cleans up on unmount', async () => {
    const managedSpy = spyOn(routeModuleLoaders, 'managedAgents').mockResolvedValue({} as never);
    const resourcesSpy = spyOn(managedSectionLoaders, 'managedResources').mockResolvedValue({} as never);
    const entitiesSpy = spyOn(managedSectionLoaders, 'entities').mockResolvedValue({} as never);
    const agentsListSpy = spyOn(managedSectionLoaders, 'agentsList').mockResolvedValue({} as never);
    const environmentsSpy = spyOn(managedSectionLoaders, 'environments').mockResolvedValue({} as never);
    const quickstartSpy = spyOn(managedSectionLoaders, 'quickstart').mockResolvedValue({} as never);
    const originalConnection = Object.getOwnPropertyDescriptor(navigator, 'connection');
    try {
      Object.defineProperty(navigator, 'connection', {
        value: { saveData: true },
        configurable: true,
      });
      const cancelSaveData = scheduleIdleSidebarPrefetch(5);
      await new Promise((resolve) => setTimeout(resolve, 25));
      expect(managedSpy).not.toHaveBeenCalled();
      cancelSaveData();

      Object.defineProperty(navigator, 'connection', {
        value: { saveData: false, effectiveType: '4g' },
        configurable: true,
      });
      const cancelBeforeFire = scheduleIdleSidebarPrefetch(50);
      cancelBeforeFire();
      await new Promise((resolve) => setTimeout(resolve, 70));
      expect(managedSpy).not.toHaveBeenCalled();

      const cancelActive = scheduleIdleSidebarPrefetch(5);
      await new Promise((resolve) => setTimeout(resolve, 30));
      expect(managedSpy).toHaveBeenCalledTimes(1);
      expect(resourcesSpy).toHaveBeenCalledTimes(1);
      expect(entitiesSpy).toHaveBeenCalledTimes(1);
      expect(agentsListSpy).toHaveBeenCalledTimes(1);
      expect(environmentsSpy).toHaveBeenCalledTimes(1);
      expect(quickstartSpy).toHaveBeenCalledTimes(1);
      cancelActive();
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
