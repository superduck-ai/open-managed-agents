import {
  Component,
  createElement,
  lazy,
  Suspense,
  useState,
  type ComponentType,
  type ReactElement,
  type ReactNode,
} from 'react';
import { useI18n } from '../i18n';
import { Button } from '../ui/button';

type LazyFn = (props: never) => ReactNode;

function LazyErrorFallback({ onRetry }: { onRetry: () => void }) {
  const { locale, msg } = useI18n();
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

class LazyErrorBoundary extends Component<
  { retryKey: number; onRetry: () => void; children: ReactNode },
  { failed: boolean }
> {
  state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  componentDidUpdate(prevProps: { retryKey: number }) {
    if (this.state.failed && prevProps.retryKey !== this.props.retryKey) {
      this.setState({ failed: false });
    }
  }
  render() {
    if (this.state.failed) return <LazyErrorFallback onRetry={this.props.onRetry} />;
    return this.props.children;
  }
}

export function lazyExport<K extends string, M extends Record<K, LazyFn>>(
  load: () => Promise<M>,
  key: K,
  fallback:
    | ReactElement
    | null
    | ((props: M[K] extends (props: infer P) => ReactNode ? P : Record<string, never>) => ReactElement | null) = (
    <div className="min-h-96" />
  ),
): (props: M[K] extends (props: infer P) => ReactNode ? P : Record<string, never>) => ReactElement {
  type Props = M[K] extends (props: infer P) => ReactNode ? P : Record<string, never>;
  let cached: ComponentType<object> | null = null;
  const createComponent = (): ComponentType<object> =>
    lazy(() =>
      load().then(
        (m) => ({ default: m[key] as unknown as ComponentType<object> }),
        (cause) => {
          cached = null;
          throw cause;
        },
      ),
    );
  return function LazyExportView(props: Props) {
    const [retryKey, setRetryKey] = useState(0);
    const [component, setComponent] = useState<ComponentType<object>>(() => (cached ??= createComponent()));
    const handleRetry = () => {
      cached = createComponent();
      setComponent(() => cached!);
      setRetryKey((value) => value + 1);
    };
    const resolvedFallback = typeof fallback === 'function' ? fallback(props) : fallback;
    return (
      <LazyErrorBoundary retryKey={retryKey} onRetry={handleRetry}>
        <Suspense fallback={resolvedFallback}>{createElement(component, props as object)}</Suspense>
      </LazyErrorBoundary>
    );
  };
}
