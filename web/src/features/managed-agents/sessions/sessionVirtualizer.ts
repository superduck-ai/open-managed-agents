import type { Virtualizer } from '@tanstack/react-virtual';

export type SessionTranscriptController = {
  scrollToEntryId: (entryId: string, align?: 'center' | 'start' | 'auto') => boolean;
  getVisibleRowIds: () => Set<string> | null;
};

export function observeVirtualScrollRect<TScrollElement extends HTMLElement, TItemElement extends Element>(
  instance: Virtualizer<TScrollElement, TItemElement>,
  callback: (rect: { width: number; height: number }) => void,
  fallbackWidth = 720,
  fallbackHeight = 800,
) {
  const element = instance.scrollElement;
  const targetWindow = instance.targetWindow;
  if (!element || !targetWindow) {
    return;
  }
  const emit = (width: number, height: number) => {
    const resolvedWidth = Math.round(width) || element.clientWidth || fallbackWidth;
    const resolvedHeight = Math.round(height) || element.clientHeight || fallbackHeight;
    callback({ width: resolvedWidth, height: resolvedHeight });
  };
  const rect = element.getBoundingClientRect();
  emit(rect.width, rect.height);
  if (!targetWindow.ResizeObserver) {
    return;
  }
  const observer = new targetWindow.ResizeObserver((entries) => {
    const entry = entries[0];
    const box = entry?.borderBoxSize?.[0];
    if (box) {
      emit(box.inlineSize, box.blockSize);
      return;
    }
    const next = element.getBoundingClientRect();
    emit(next.width, next.height);
  });
  observer.observe(element, { box: 'border-box' });
  return () => observer.disconnect();
}

export function measureVirtualItemHeight<TScrollElement extends Element, TItemElement extends Element>(
  element: TItemElement,
  _entry: ResizeObserverEntry | undefined,
  instance: Virtualizer<TScrollElement, TItemElement>,
) {
  const rectHeight = element.getBoundingClientRect().height;
  if (rectHeight > 0) {
    return rectHeight;
  }
  if (element instanceof HTMLElement && element.offsetHeight > 0) {
    return element.offsetHeight;
  }
  const rawIndex = element.getAttribute('data-index');
  const index = rawIndex === null ? NaN : Number(rawIndex);
  return Number.isFinite(index) ? instance.options.estimateSize(index) : 80;
}

export function scrollVirtualizerToIndex<TScrollElement extends HTMLElement, TItemElement extends Element>(
  virtualizer: Virtualizer<TScrollElement, TItemElement>,
  index: number,
  align: 'center' | 'start' | 'auto' = 'center',
) {
  const element = virtualizer.scrollElement;
  if (element && element.scrollHeight > 0) {
    virtualizer.scrollToIndex(index, { align });
    return;
  }
  const item = virtualizer.measurementsCache[index];
  if (!element || !item) {
    virtualizer.scrollToIndex(index, { align });
    return;
  }
  const viewportSize = virtualizer.scrollRect?.height || element.clientHeight || 800;
  const maxOffset = Math.max(0, virtualizer.getTotalSize() - viewportSize);
  const rawOffset = align === 'center' ? item.start + (item.size - viewportSize) / 2 : item.start;
  element.scrollTop = Math.max(0, Math.min(maxOffset, rawOffset));
  const ScrollEvent = element.ownerDocument.defaultView?.Event ?? Event;
  element.dispatchEvent(new ScrollEvent('scroll'));
}
