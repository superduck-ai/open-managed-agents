import { type RefObject, useEffect, useLayoutEffect, useRef } from 'react';
import { useMessageScroller } from '../../../shared/ui/message-scroller';

const VIRTUAL_BOTTOM_PIN_EPSILON = 24;

export function FollowSentSessionMessage({ version }: { version: number }) {
  const { scrollToEnd } = useMessageScroller();
  const previousVersion = useRef(version);
  useLayoutEffect(() => {
    if (version !== previousVersion.current) {
      previousVersion.current = version;
      scrollToEnd({ behavior: 'auto' });
    }
  }, [scrollToEnd, version]);
  return null;
}

export function FollowVirtualBottom({
  scrollerRef,
  itemCount,
  autoScroll,
}: {
  scrollerRef: RefObject<HTMLDivElement | null>;
  itemCount: number;
  autoScroll: boolean;
}) {
  const { scrollToEnd } = useMessageScroller();
  const pinnedRef = useRef(autoScroll);
  const previousCountRef = useRef(itemCount);

  useEffect(() => {
    if (!autoScroll) {
      pinnedRef.current = false;
    }
  }, [autoScroll]);

  useEffect(() => {
    const viewport = scrollerRef.current;
    if (!viewport) return;
    const updatePinned = () => {
      if (viewport.scrollHeight <= viewport.clientHeight) {
        pinnedRef.current = autoScroll;
        return;
      }
      const distanceToEnd = viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight;
      pinnedRef.current = distanceToEnd <= VIRTUAL_BOTTOM_PIN_EPSILON;
    };
    viewport.addEventListener('scroll', updatePinned, { passive: true });
    return () => viewport.removeEventListener('scroll', updatePinned);
  }, [autoScroll, scrollerRef]);

  useLayoutEffect(() => {
    const previousCount = previousCountRef.current;
    previousCountRef.current = itemCount;
    if (autoScroll && pinnedRef.current && previousCount > 0 && itemCount > previousCount) {
      scrollToEnd({ behavior: 'auto' });
    }
  }, [autoScroll, itemCount, scrollToEnd]);

  return null;
}
