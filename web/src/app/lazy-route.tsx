import {
  Component,
  Suspense,
  lazy,
  useEffect,
  type ComponentType,
  type ErrorInfo,
  type ReactElement,
  type ReactNode,
} from 'react';
import { Button } from '../shared/ui/button';
import { Skeleton } from '../shared/ui/skeleton';

const CHUNK_RELOAD_STORAGE_KEY = 'oma.chunkReloadAttempt';

const CHUNK_ERROR_PATTERNS = [
  /Failed to fetch dynamically imported module/i,
  /Importing a module script failed/i,
  /error loading dynamically imported module/i,
  /Loading chunk [\w-]+ failed/i,
  /ChunkLoadError/i,
  /Unable to preload CSS/i,
];

export function isChunkLoadError(error: unknown): boolean {
  if (!error) return false;
  const name = typeof error === 'object' && 'name' in error ? String(error.name ?? '') : '';
  const message =
    error instanceof Error
      ? error.message
      : typeof error === 'object' && 'message' in error
        ? String(error.message ?? '')
        : String(error);
  return CHUNK_ERROR_PATTERNS.some((pattern) => pattern.test(name) || pattern.test(message));
}

export function currentBuildIdentifier(): string {
  if (typeof document === 'undefined') return 'ssr';
  const entryScript = document.querySelector<HTMLScriptElement>('script[type="module"][src*="/assets/"]');
  return entryScript?.getAttribute('src') || 'dev';
}

function chunkReloadMarkerKey(locationHref: string, buildId: string): string {
  return `${buildId}|${locationHref}`;
}

export function attemptChunkErrorReload(
  storage: Pick<Storage, 'getItem' | 'setItem'> | undefined = typeof window !== 'undefined'
    ? window.sessionStorage
    : undefined,
  locationHref: string = typeof window !== 'undefined' ? window.location.href : '',
  reload: () => void = () => window.location.reload(),
  buildId: string = currentBuildIdentifier(),
): boolean {
  if (!storage || !locationHref) return false;
  const markerKey = chunkReloadMarkerKey(locationHref, buildId);
  try {
    const raw = storage.getItem(CHUNK_RELOAD_STORAGE_KEY);
    if (raw) {
      const parsed = JSON.parse(raw) as { key?: string };
      if (parsed.key === markerKey) {
        return false;
      }
    }
    storage.setItem(CHUNK_RELOAD_STORAGE_KEY, JSON.stringify({ key: markerKey }));
  } catch {
    return false;
  }
  reload();
  return true;
}

export function clearChunkErrorReloadAttempt(
  storage: Pick<Storage, 'getItem' | 'removeItem'> | undefined = typeof window !== 'undefined'
    ? window.sessionStorage
    : undefined,
  locationHref: string = typeof window !== 'undefined' ? window.location.href : '',
  buildId: string = currentBuildIdentifier(),
) {
  if (!storage || !locationHref) return;
  const markerKey = chunkReloadMarkerKey(locationHref, buildId);
  try {
    const raw = storage.getItem(CHUNK_RELOAD_STORAGE_KEY);
    if (!raw) return;
    const parsed = JSON.parse(raw) as { key?: string };
    if (parsed.key === markerKey) {
      storage.removeItem(CHUNK_RELOAD_STORAGE_KEY);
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

function RouteChunkLoadedMarker() {
  useEffect(() => {
    clearChunkErrorReloadAttempt();
  }, []);
  return null;
}

export function lazyRoute<TProps extends object, TModule>(
  loader: () => Promise<TModule>,
  pick: (module: TModule) => ComponentType<TProps>,
): (props: TProps) => ReactElement {
  const LazyComponent = lazy(async () => {
    const module = await loader();
    return { default: pick(module) };
  });

  return function LazyRouteView(props: TProps): ReactElement {
    return (
      <RouteChunkErrorBoundary>
        <Suspense fallback={<RouteSuspenseFallback />}>
          <RouteChunkLoadedMarker />
          <LazyComponent {...props} />
        </Suspense>
      </RouteChunkErrorBoundary>
    );
  };
}
