import {
  Component,
  Suspense,
  createContext,
  lazy,
  useContext,
  useEffect,
  type ComponentType,
  type ErrorInfo,
  type ReactElement,
  type ReactNode,
} from 'react';
import { Button } from '../shared/ui/button';
import { isChunkLoadError } from '../shared/ui/optional-lazy-boundary';
import { Skeleton } from '../shared/ui/skeleton';

export { isChunkLoadError };

const CHUNK_RELOAD_STORAGE_KEY = 'oma.chunkReloadAttempt';
const MAX_TRACKED_BUILDS = 6;

type ChunkReloadState = {
  href: string;
  builds: string[];
};

export function currentBuildIdentifier(): string {
  if (typeof document === 'undefined') return 'ssr';
  const entryScript = document.querySelector<HTMLScriptElement>('script[type="module"][src*="/assets/"]');
  return entryScript?.getAttribute('src') || 'dev';
}

function safeSessionStorage(): Storage | undefined {
  if (typeof window === 'undefined') return undefined;
  try {
    return window.sessionStorage;
  } catch {
    return undefined;
  }
}

function currentLocationHref(): string {
  if (typeof window === 'undefined') return '';
  try {
    return window.location.href;
  } catch {
    return '';
  }
}

function readChunkReloadState(storage: Pick<Storage, 'getItem'>): ChunkReloadState | null {
  try {
    const raw = storage.getItem(CHUNK_RELOAD_STORAGE_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as { href?: unknown; builds?: unknown };
    if (typeof parsed.href !== 'string' || !Array.isArray(parsed.builds)) return null;
    const builds = parsed.builds.filter((entry): entry is string => typeof entry === 'string' && entry.length > 0);
    return { href: parsed.href, builds };
  } catch {
    return null;
  }
}

export function attemptChunkErrorReload(
  storage?: Pick<Storage, 'getItem' | 'setItem'>,
  locationHref?: string,
  reload: () => void = () => window.location.reload(),
  buildId: string = currentBuildIdentifier(),
): boolean {
  const targetStorage = storage ?? safeSessionStorage();
  const targetHref = locationHref ?? currentLocationHref();
  if (!targetStorage || !targetHref) return false;
  try {
    const previous = readChunkReloadState(targetStorage);
    let nextBuilds: string[];
    if (previous && previous.href === targetHref) {
      if (previous.builds.includes(buildId) || previous.builds.length >= MAX_TRACKED_BUILDS) {
        return false;
      }
      nextBuilds = [...previous.builds, buildId];
    } else {
      nextBuilds = [buildId];
    }
    targetStorage.setItem(CHUNK_RELOAD_STORAGE_KEY, JSON.stringify({ href: targetHref, builds: nextBuilds }));
  } catch {
    return false;
  }
  reload();
  return true;
}

export function clearChunkErrorReloadOnDeparture(
  storage?: Pick<Storage, 'getItem' | 'removeItem'>,
  locationHref?: string,
) {
  const targetStorage = storage ?? safeSessionStorage();
  const targetHref = locationHref ?? currentLocationHref();
  if (!targetStorage || !targetHref) return;
  try {
    const previous = readChunkReloadState(targetStorage);
    if (previous && previous.href !== targetHref) {
      targetStorage.removeItem(CHUNK_RELOAD_STORAGE_KEY);
    }
  } catch {
    return;
  }
}

export function RouteSuspenseFallback() {
  return (
    <div role="status" className="space-y-4 py-2" aria-busy="true">
      <span className="sr-only">Loading page…</span>
      <Skeleton className="h-7 w-44 rounded-lg" />
      <Skeleton className="h-4 w-72 rounded-md" />
      <Skeleton className="h-56 w-full rounded-xl" />
    </div>
  );
}

type BoundaryProps = {
  children: ReactNode;
  onRetry?: () => void;
  onChunkReload?: () => void;
};

type BoundaryState = {
  error: unknown;
};

export class RouteChunkErrorBoundary extends Component<BoundaryProps, BoundaryState> {
  state: BoundaryState = { error: null };

  static getDerivedStateFromError(error: unknown): BoundaryState {
    return { error };
  }

  componentDidCatch(error: unknown, _info: ErrorInfo) {
    if (isChunkLoadError(error)) {
      if (this.props.onChunkReload) {
        this.props.onChunkReload();
      } else {
        attemptChunkErrorReload();
      }
    }
  }

  render() {
    if (!this.state.error) {
      return this.props.children;
    }
    const chunkFailure = isChunkLoadError(this.state.error);
    return (
      <div role="alert" className="flex min-h-[240px] flex-col items-start justify-center gap-3 p-6 text-foreground">
        <h2 className="text-base font-medium">
          {chunkFailure ? 'A new version of the console is available.' : 'This page could not be loaded.'}
        </h2>
        <p className="text-sm text-muted-foreground">
          {chunkFailure
            ? 'The cached page module is no longer available after an update. Reload to load the latest version.'
            : 'Please retry or reload the page.'}
        </p>
        <div className="flex items-center gap-2">
          <Button
            type="button"
            onClick={() => {
              window.location.reload();
            }}
          >
            Reload page
          </Button>
          {!chunkFailure && (
            <Button
              type="button"
              variant="outline"
              onClick={() => {
                this.setState({ error: null });
                this.props.onRetry?.();
              }}
            >
              Retry
            </Button>
          )}
        </div>
      </div>
    );
  }
}

function RouteDepartureMarker() {
  useEffect(() => {
    clearChunkErrorReloadOnDeparture();
  }, []);
  return null;
}

const resolvedModules = new WeakMap<() => Promise<unknown>, unknown>();
const pendingModules = new WeakMap<() => Promise<unknown>, Promise<unknown>>();
const HasRouteSuspenseContext = createContext(false);

export function loadCachedModule<TModule>(loader: () => Promise<TModule>): Promise<TModule> {
  if (resolvedModules.has(loader)) {
    return Promise.resolve(resolvedModules.get(loader) as TModule);
  }
  const existing = pendingModules.get(loader);
  if (existing) {
    return existing as Promise<TModule>;
  }
  const promise = loader()
    .then((module) => {
      resolvedModules.set(loader, module);
      pendingModules.delete(loader);
      return module;
    })
    .catch((error) => {
      pendingModules.delete(loader);
      throw error;
    });
  pendingModules.set(loader, promise);
  return promise;
}

export function getResolvedModule<TModule>(loader: () => Promise<TModule>): TModule | undefined {
  return resolvedModules.get(loader) as TModule | undefined;
}

export function RouteOutletBoundary({ children }: { children: ReactNode }) {
  return (
    <RouteChunkErrorBoundary>
      <HasRouteSuspenseContext.Provider value={true}>
        <Suspense fallback={<RouteSuspenseFallback />}>{children}</Suspense>
      </HasRouteSuspenseContext.Provider>
    </RouteChunkErrorBoundary>
  );
}

export function lazyRoute<TProps extends object, TModule>(
  loader: () => Promise<TModule>,
  pick: (module: TModule) => ComponentType<TProps>,
): (props: TProps) => ReactElement {
  const LazyComponent = lazy(async () => {
    const module = await loadCachedModule(loader);
    return { default: pick(module) };
  });

  return function LazyRouteView(props: TProps): ReactElement {
    const hasParentSuspense = useContext(HasRouteSuspenseContext);
    const resolvedModule = getResolvedModule(loader);
    if (resolvedModule) {
      const ResolvedComponent = pick(resolvedModule);
      return (
        <RouteChunkErrorBoundary>
          <RouteDepartureMarker />
          <ResolvedComponent {...props} />
        </RouteChunkErrorBoundary>
      );
    }
    const content = (
      <>
        <RouteDepartureMarker />
        <LazyComponent {...props} />
      </>
    );
    return (
      <RouteChunkErrorBoundary>
        {hasParentSuspense ? content : <Suspense fallback={<RouteSuspenseFallback />}>{content}</Suspense>}
      </RouteChunkErrorBoundary>
    );
  };
}
