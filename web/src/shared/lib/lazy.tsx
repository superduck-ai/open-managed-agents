import {
  PureComponent,
  createElement,
  lazy,
  useEffect,
  Suspense,
  type ComponentType,
  type ReactElement,
  type ReactNode,
} from 'react';
import { useRouter } from '@tanstack/react-router';
import { useI18n } from '../i18n';
import { Button } from '../ui/button';
import { Skeleton } from '../ui/skeleton';

type LazyFn = (props: never) => ReactNode;

export function LazyViewFallback() {
  const { locale } = useI18n();
  return (
    <div aria-busy="true" role="status" className="min-h-96 space-y-6">
      <div className="space-y-2">
        <Skeleton className="h-7 w-44" />
        <p className="text-sm text-muted-foreground">{locale === 'zh-CN' ? '正在加载…' : 'Loading…'}</p>
      </div>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        <Skeleton className="h-32 w-full rounded-xl" />
        <Skeleton className="h-32 w-full rounded-xl" />
        <Skeleton className="h-32 w-full rounded-xl" />
      </div>
    </div>
  );
}

function LazyErrorFallback({ onRetry }: { onRetry: () => void }) {
  const { locale, msg } = useI18n();
  const router = useRouter({ warn: false });
  useEffect(
    () =>
      router?.subscribe('onResolved', ({ pathChanged }) => {
        if (pathChanged) onRetry();
      }),
    [router, onRetry],
  );
  return (
    <div
      role="alert"
      className="flex flex-wrap items-center justify-between gap-3 rounded-lg border-[0.5px] border-border bg-muted/20 p-4 text-sm text-foreground"
    >
      <span>{locale === 'zh-CN' ? '加载组件失败，请重试。' : 'Failed to load view. Retry to try again.'}</span>
      <Button type="button" variant="outline" size="sm" onClick={onRetry}>
        {msg('common.retry', 'Retry')}
      </Button>
    </div>
  );
}

class ViewLoadError extends Error {}

type ViewProps<F> = F extends (props: infer P) => ReactNode ? P & object : object;

export function lazyExport<K extends string, M extends Record<K, LazyFn>>(
  load: () => Promise<M>,
  key: K,
  fallback: ReactElement | null | ((props: Readonly<ViewProps<M[K]>>) => ReactElement | null) = <LazyViewFallback />,
) {
  type Props = ViewProps<M[K]>;
  let cached: ComponentType<object> | null = null;
  const createComponent = (): ComponentType<object> =>
    lazy(() =>
      load().then(
        (m) => ({ default: m[key] as unknown as ComponentType<object> }),
        (cause) => {
          cached = null;
          throw new ViewLoadError(key, { cause });
        },
      ),
    );
  class LazyErrorBoundary extends PureComponent<Props, { failed: boolean }> {
    state = { failed: false };
    static getDerivedStateFromError(error: unknown) {
      if (!(error instanceof ViewLoadError)) throw error;
      return { failed: true };
    }
    componentDidUpdate(previous: Props, state: { failed: boolean }) {
      if (state.failed && this.state.failed && previous !== this.props) this.setState({ failed: false });
    }
    render() {
      if (this.state.failed) return <LazyErrorFallback onRetry={() => this.setState({ failed: false })} />;
      return (
        <Suspense fallback={typeof fallback === 'function' ? fallback(this.props) : fallback}>
          {createElement((cached ??= createComponent()), this.props)}
        </Suspense>
      );
    }
  }

  return function LazyExportView(props: Props) {
    return <LazyErrorBoundary {...props} />;
  };
}
