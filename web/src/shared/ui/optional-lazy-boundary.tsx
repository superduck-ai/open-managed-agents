import { Component, Suspense, type ErrorInfo, type ReactNode } from 'react';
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
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4">
      <div
        role="alertdialog"
        aria-modal="true"
        aria-label={title}
        className="w-full max-w-md space-y-4 rounded-xl border border-border bg-background p-6 text-foreground shadow-lg"
      >
        <div className="space-y-1.5">
          <h2 className="text-base font-medium">{title}</h2>
          <p className="text-sm text-muted-foreground">{description}</p>
        </div>
        <div className="flex justify-end gap-2">
          <Button type="button" variant="outline" onClick={onDismiss}>
            {dismissLabel}
          </Button>
          <Button type="button" onClick={() => window.location.reload()}>
            {reloadLabel}
          </Button>
        </div>
      </div>
    </div>
  );
}
