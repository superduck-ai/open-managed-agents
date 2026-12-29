import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import { preloadRouteForHref, resetRoutePreloadCacheForTest, routeModuleLoaders } from './route-preload';

afterEach(() => {
  resetRoutePreloadCacheForTest();
});

describe('route chunk preloading on hover and focus', () => {
  test('maps workspace and settings hrefs to matching lazy loaders and deduplicates repeated prefetches', () => {
    const dashboardSpy = spyOn(routeModuleLoaders, 'dashboard').mockResolvedValue({} as never);
    const managedSpy = spyOn(routeModuleLoaders, 'managedAgents').mockResolvedValue({} as never);
    const analyticsSpy = spyOn(routeModuleLoaders, 'analytics').mockResolvedValue({} as never);
    const settingsSpy = spyOn(routeModuleLoaders, 'organizationSettings').mockResolvedValue({} as never);
    const workbenchSpy = spyOn(routeModuleLoaders, 'workbench').mockResolvedValue({} as never);
    try {
      preloadRouteForHref('/dashboard');
      preloadRouteForHref('/workspaces/ws_1/dashboard');
      expect(dashboardSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workspaces/ws_1/agents');
      preloadRouteForHref('/workspaces/ws_1/sessions');
      expect(managedSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workspaces/ws_1/usage');
      expect(analyticsSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/settings/members');
      expect(settingsSpy).toHaveBeenCalledTimes(1);

      preloadRouteForHref('/workbench');
      expect(workbenchSpy).toHaveBeenCalledTimes(1);
    } finally {
      dashboardSpy.mockRestore();
      managedSpy.mockRestore();
      analyticsSpy.mockRestore();
      settingsSpy.mockRestore();
      workbenchSpy.mockRestore();
    }
  });
});
