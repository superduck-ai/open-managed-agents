import { Component, Suspense, useEffect, useRef, type ErrorInfo, type ReactNode } from 'react';
import { Button } from './button';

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

type OptionalLazyBoundaryProps = {
  children: ReactNode;
  fallback?: ReactNode | ((reset: () => void) => ReactNode);
  suspenseFallback?: ReactNode;
};

type OptionalLazyBoundaryState = {
  hasError: boolean;
};

export class OptionalLazyBoundary extends Component<OptionalLazyBoundaryProps, OptionalLazyBoundaryState> {
  state: OptionalLazyBoundaryState = { hasError: false };

  static getDerivedStateFromError(): OptionalLazyBoundaryState {
    return { hasError: true };
  }

  componentDidCatch(error: unknown, _info: ErrorInfo) {
    if (!isChunkLoadError(error)) {
      console.error(error);
    }
  }

  reset = () => {
    this.setState({ hasError: false });
  };

  render() {
    if (this.state.hasError) {
      const { fallback } = this.props;
      if (typeof fallback === 'function') {
        return fallback(this.reset);
      }
      return fallback ?? null;
    }
    return <Suspense fallback={this.props.suspenseFallback ?? null}>{this.props.children}</Suspense>;
  }
}

export function LazyDialogErrorFallback({
  title,
  description,
  dismissLabel,
  reloadLabel,
  onDismiss,
}: {
  title: string;
  description: string;
  dismissLabel: string;
  reloadLabel: string;
  onDismiss: () => void;
}) {
  const dismissButtonRef = useRef<HTMLButtonElement | null>(null);
  const onDismissRef = useRef(onDismiss);
  onDismissRef.current = onDismiss;

  useEffect(() => {
    const previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    dismissButtonRef.current?.focus();
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        onDismissRef.current();
      }
    };
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('keydown', handleKeyDown);
      if (previousFocus?.isConnected) {
        previousFocus.focus();
      }
    };
  }, []);

  return (
    <div
      role="alert"
      className="fixed right-4 bottom-4 z-50 w-[calc(100%-2rem)] max-w-md space-y-3 rounded-xl border border-border bg-popover p-4 text-popover-foreground shadow-lg"
    >
      <div className="space-y-1">
        <h2 className="text-sm font-medium">{title}</h2>
        <p className="text-sm text-muted-foreground">{description}</p>
      </div>
      <div className="flex justify-end gap-2">
        <Button ref={dismissButtonRef} type="button" variant="outline" size="sm" onClick={onDismiss}>
          {dismissLabel}
        </Button>
        <Button type="button" size="sm" onClick={() => window.location.reload()}>
          {reloadLabel}
        </Button>
      </div>
    </div>
  );
}
