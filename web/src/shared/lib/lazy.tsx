import { createElement, lazy, Suspense, type ComponentType, type ReactElement, type ReactNode } from 'react';

type LazyFn = (props: never) => ReactNode;

export function lazyExport<K extends string, M extends Record<K, LazyFn>>(
  load: () => Promise<M>,
  key: K,
  fallback: ReactElement | null = <div className="min-h-96" />,
): (props: M[K] extends (props: infer P) => ReactNode ? P : Record<string, never>) => ReactElement {
  const Component = lazy(() => load().then((m) => ({ default: m[key] as unknown as ComponentType<object> })));
  return function LazyExportView(props: M[K] extends (props: infer P) => ReactNode ? P : Record<string, never>) {
    return <Suspense fallback={fallback}>{createElement(Component, props as object)}</Suspense>;
  };
}
