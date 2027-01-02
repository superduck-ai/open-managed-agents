import { type SessionTimelineTick } from '../types';
import { memo, useEffect, useRef } from 'react';

const TIMELINE_CANVAS_THRESHOLD = 120;

type TickPalette = Record<string, { color: string; alpha: number }>;

function readCssColor(style: CSSStyleDeclaration, name: string, fallback: string) {
  const value = style.getPropertyValue(name).trim();
  return value || fallback;
}

function resolveTickPalette(element: HTMLElement): TickPalette {
  const style = window.getComputedStyle(element);
  const user = readCssColor(style, '--session-speaker-user', '#e5484d');
  const agent = readCssColor(style, '--session-speaker-agent', '#6e56cf');
  const destructive = readCssColor(style, '--destructive', '#e5484d');
  const chart2 = readCssColor(style, '--chart-2', '#2a9d90');
  const muted = readCssColor(style, '--muted-foreground', '#71717a');
  return {
    user: { color: user, alpha: 0.63 },
    error: { color: destructive, alpha: 0.9 },
    agent: { color: agent, alpha: 0.63 },
    thinking: { color: agent, alpha: 0.63 },
    subagent: { color: chart2, alpha: 0.72 },
    thread: { color: chart2, alpha: 0.72 },
    tool_use: { color: muted, alpha: 0.54 },
    result: { color: muted, alpha: 0.54 },
    default: { color: muted, alpha: 0.36 },
  };
}

export function shouldUseTimelineCanvas(tickCount: number) {
  return tickCount > TIMELINE_CANVAS_THRESHOLD && typeof document !== 'undefined';
}

export const SessionTimelineTickCanvas = memo(function SessionTimelineTickCanvas({
  ticks,
  selectedEntryId,
  pointedTickId,
  visibleIds,
  trackWidthPx,
}: {
  ticks: SessionTimelineTick[];
  selectedEntryId: string | null;
  pointedTickId: string | null;
  visibleIds?: Set<string>;
  trackWidthPx: number;
}) {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const draw = () => {
      const context = canvas.getContext('2d');
      if (!context) return;
      const width = canvas.clientWidth || trackWidthPx || 1_000;
      const height = canvas.clientHeight || 28;
      if (width <= 0 || height <= 0) return;
      const dpr = typeof window !== 'undefined' && window.devicePixelRatio ? Math.min(window.devicePixelRatio, 2) : 1;
      const pixelWidth = Math.max(1, Math.round(width * dpr));
      const pixelHeight = Math.max(1, Math.round(height * dpr));
      if (canvas.width !== pixelWidth || canvas.height !== pixelHeight) {
        canvas.width = pixelWidth;
        canvas.height = pixelHeight;
      }
      context.setTransform(dpr, 0, 0, dpr, 0, 0);
      context.clearRect(0, 0, width, height);

      const palette = resolveTickPalette(canvas);
      const barTop = 2;
      const barHeight = Math.max(1, height - 4);
      for (let index = 0; index < ticks.length; index += 1) {
        const tick = ticks[index];
        if (
          tick.type === 'status_idle' ||
          tick.open ||
          tick.id === selectedEntryId ||
          tick.id === pointedTickId ||
          (visibleIds && !visibleIds.has(tick.id))
        ) {
          continue;
        }
        const x = (tick.leftPct / 100) * width;
        const w = Math.max(3, (tick.widthPct / 100) * width);
        const paint = palette[tick.type] ?? palette.default;
        context.globalAlpha = paint.alpha;
        context.fillStyle = paint.color;
        context.fillRect(x, barTop, w, barHeight);
      }
      context.globalAlpha = 1;
    };
    draw();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(draw);
    observer.observe(canvas);
    return () => observer.disconnect();
  }, [pointedTickId, selectedEntryId, ticks, trackWidthPx, visibleIds]);

  return (
    <canvas
      ref={canvasRef}
      data-testid="session-timeline-canvas"
      className="pointer-events-none absolute inset-0 h-full w-full rounded-sm"
      aria-hidden
    />
  );
});
