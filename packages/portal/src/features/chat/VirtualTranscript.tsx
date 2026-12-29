import { useLayoutEffect, useRef, useState, type FocusEvent, type ReactNode } from 'react';

const ROW_GAP = 16;
const FOLLOW_THRESHOLD = 48;
const NEAR_START_THRESHOLD = 120;
const ESTIMATED_HEIGHT = 96;
const FALLBACK_VIEWPORT = 600;
const OVERSCAN_PX = 240;
const MIN_OVERSCAN = 2;
const MAX_OVERSCAN = 6;
const SCROLL_KEYS = new Set(['ArrowUp', 'ArrowDown', 'PageUp', 'PageDown', 'Home', 'End', ' ']);

export interface VirtualTranscriptRow {
  key: string;
  parentKey?: string;
  previewKey?: string;
  anchorable?: boolean;
}

interface Anchor {
  key: string;
  offset: number;
  index: number;
  fallbacks: readonly string[];
}

interface Layout {
  keys: Map<string, number>;
  previews: Map<string, number>;
  offsets: number[];
  total: number;
}

interface View {
  resetKey: string;
  rows: readonly VirtualTranscriptRow[];
  heights: ReadonlyMap<string, number>;
  layout: Layout;
  viewport: number;
  scrollTop: number;
  follow: boolean;
  anchor: Anchor | null;
  focusedKey: string | null;
}

interface Engine {
  lastTop: number;
  pendingTop: number | null;
  cancelEcho: (() => void) | null;
  nearStartFired: boolean;
  observed: Set<Element>;
  observer: ResizeObserver | null;
  measure: (nodes?: HTMLElement[]) => void;
}

const viewHeight = (height: number) => (height > 0 ? height : FALLBACK_VIEWPORT);
const isAnchorable = (row: VirtualTranscriptRow | undefined) => row !== undefined && row.anchorable !== false;
const locate = (layout: Layout, key: string) => layout.keys.get(key) ?? layout.previews.get(key) ?? -1;
const clampTop = (value: number, total: number, viewport: number) =>
  Math.max(0, Math.min(value, Math.max(0, total - viewHeight(viewport))));
const rowHeight = (layout: Layout, i: number) =>
  (layout.offsets[i + 1] ?? layout.total) - (layout.offsets[i] ?? 0) - (i + 2 < layout.offsets.length ? ROW_GAP : 0);
const queryRows = (track: HTMLElement, filter = '') =>
  Array.from(track.querySelectorAll<HTMLElement>(`[data-row-key]${filter}`));

function buildLayout(rows: readonly VirtualTranscriptRow[], heights: ReadonlyMap<string, number>): Layout {
  const keys = new Map<string, number>();
  const previews = new Map<string, number>();
  const offsets: number[] = [];
  let total = 0;
  for (let i = 0; i < rows.length; i += 1) {
    offsets.push(total);
    const row = rows[i];
    if (row) {
      keys.set(row.key, i);
      if (row.previewKey !== undefined && !previews.has(row.previewKey)) previews.set(row.previewKey, i);
      total += heights.get(row.key) ?? ESTIMATED_HEIGHT;
    }
    if (i + 1 < rows.length) total += ROW_GAP;
  }
  offsets.push(total);
  return { keys, previews, offsets, total };
}

function searchOffset(offsets: readonly number[], target: number, upper = false): number {
  const count = offsets.length - 1;
  if (count <= 0) return 0;
  let low = 0;
  let high = upper ? count : count - 1;
  while (low < high) {
    const mid = (low + high) >> 1;
    const value = upper ? (offsets[mid] ?? 0) : (offsets[mid + 1] ?? 0);
    if (upper ? value < target : value <= target) low = mid + 1;
    else high = mid;
  }
  return low;
}

function visibleWindow({ rows, layout, viewport, scrollTop, follow }: View) {
  const count = rows.length;
  if (count === 0) return { start: 0, end: 0, paddingTop: 0, paddingBottom: 0 };
  const height = viewHeight(viewport);
  const top = follow ? Math.max(0, layout.total - height) : Math.max(0, scrollTop);
  const bottom = follow ? layout.total : Math.min(layout.total, top + height);
  let start = searchOffset(layout.offsets, top);
  let end = Math.min(count, Math.max(start + 1, searchOffset(layout.offsets, bottom, true)));
  for (let n = 0; start > 0 && n < MAX_OVERSCAN; n += 1) {
    if (n >= MIN_OVERSCAN && (layout.offsets[start] ?? 0) <= top - OVERSCAN_PX) break;
    start -= 1;
  }
  for (let n = 0; end < count && n < MAX_OVERSCAN; n += 1) {
    if (n >= MIN_OVERSCAN && (layout.offsets[end] ?? 0) >= bottom + OVERSCAN_PX) break;
    end += 1;
  }
  const paddingBottom = end >= count ? 0 : Math.max(0, layout.total - (layout.offsets[end] ?? layout.total) + ROW_GAP);
  return { start, end, paddingTop: layout.offsets[start] ?? 0, paddingBottom };
}

function makeAnchor(rows: readonly VirtualTranscriptRow[], index: number, offset: number): Anchor | null {
  const row = rows[index];
  if (!row || !isAnchorable(row)) return null;
  const fallbacks = [1, -1, 2, -2].flatMap((delta) => {
    const candidate = rows[index + delta];
    return isAnchorable(candidate) ? candidate.key : [];
  });
  if (row.parentKey !== undefined) fallbacks.unshift(row.parentKey);
  return { key: row.key, offset, index, fallbacks };
}

function anchorAt(state: View, scrollTop: number): Anchor | null {
  const { rows, layout } = state;
  if (rows.length === 0) return null;
  let index = searchOffset(layout.offsets, scrollTop);
  if ((layout.offsets[index] ?? 0) + rowHeight(layout, index) <= scrollTop)
    index = Math.min(rows.length - 1, index + 1);
  while (index + 1 < rows.length && !isAnchorable(rows[index])) index += 1;
  return makeAnchor(rows, index, (layout.offsets[index] ?? 0) - scrollTop);
}

function settle(state: View): View {
  const { rows, layout, viewport, anchor } = state;
  if (state.follow || rows.length === 0) {
    return { ...state, scrollTop: clampTop(layout.total, layout.total, viewport), anchor: null };
  }
  if (!anchor) {
    return {
      ...state,
      scrollTop: clampTop(state.scrollTop, layout.total, viewport),
      anchor: anchorAt(state, state.scrollTop),
    };
  }
  let index = locate(layout, anchor.key);
  let offset = index >= 0 && anchor.offset < 0 && anchor.offset + rowHeight(layout, index) <= 0 ? 0 : anchor.offset;
  if (index < 0) {
    index = anchor.fallbacks.map((key) => locate(layout, key)).find((hit) => isAnchorable(rows[hit])) ?? -1;
    offset = index >= 0 ? Math.max(0, Math.min(anchor.offset, viewHeight(viewport) - 1)) : 0;
    if (index < 0) {
      index = Math.min(anchor.index, rows.length - 1);
      if (!isAnchorable(rows[index])) index = rows.findIndex(isAnchorable);
      if (index < 0) return { ...state, anchor: null };
    }
  }
  const target = (layout.offsets[index] ?? 0) - offset;
  return { ...state, scrollTop: clampTop(target, layout.total, viewport), anchor: makeAnchor(rows, index, offset) };
}

function freshState(resetKey: string, rows: readonly VirtualTranscriptRow[], viewport = 0): View {
  const heights = new Map<string, number>();
  const layout = buildLayout(rows, heights);
  const scrollTop = clampTop(layout.total, layout.total, viewport);
  return { resetKey, rows, heights, layout, viewport, scrollTop, follow: true, anchor: null, focusedKey: null };
}

function reconcile(prev: View, resetKey: string, rows: readonly VirtualTranscriptRow[]): View {
  if (resetKey !== prev.resetKey) return freshState(resetKey, rows, prev.viewport);
  if (rows === prev.rows) return prev;
  const nextHeights = new Map<string, number>();
  let inherited = false;
  for (const row of rows) {
    const exact = prev.heights.get(row.key);
    const value = exact ?? (row.previewKey !== undefined ? prev.heights.get(row.previewKey) : undefined);
    if (value !== undefined) {
      nextHeights.set(row.key, value);
      if (exact === undefined) inherited = true;
    }
  }
  const heights = inherited || nextHeights.size !== prev.heights.size ? nextHeights : prev.heights;
  const layout = buildLayout(rows, heights);
  const focusedIndex = prev.focusedKey !== null ? locate(layout, prev.focusedKey) : -1;
  const focusedKey = focusedIndex >= 0 ? (rows[focusedIndex]?.key ?? null) : null;
  return settle({ ...prev, rows, heights, layout, focusedKey });
}

function hasGeometry(track: HTMLElement, flowRows: readonly HTMLElement[], paddingTop: number): boolean {
  const [first, second] = flowRows;
  if (!first) return false;
  if (second) return second.getBoundingClientRect().top > first.getBoundingClientRect().top;
  return (
    paddingTop === 0 ||
    Math.abs(first.getBoundingClientRect().top - track.getBoundingClientRect().top - paddingTop) <= 1
  );
}

function clearPending(engine: Engine): void {
  engine.pendingTop = null;
  engine.cancelEcho?.();
  engine.cancelEcho = null;
}

function writeScrollTop(viewport: HTMLElement, engine: Engine, nextTop: number): void {
  const target = Math.max(0, nextTop);
  const previous = viewport.scrollTop;
  if (Math.abs(previous - target) < 0.5) {
    engine.lastTop = previous;
    return;
  }
  clearPending(engine);
  viewport.scrollTop = target;
  engine.lastTop = viewport.scrollTop;
  if (Math.abs(engine.lastTop - previous) < 0.5) return;
  engine.pendingTop = engine.lastTop;
  const finish = () => clearPending(engine);
  const useRaf = typeof requestAnimationFrame === 'function';
  const id = useRaf ? requestAnimationFrame(finish) : window.setTimeout(finish, 0);
  engine.cancelEcho = () => (useRaf ? cancelAnimationFrame(id) : window.clearTimeout(id));
}

export function VirtualTranscript({
  rows,
  detached = false,
  renderRow,
  resetKey,
  onFollowChange,
  onNearStart,
  label,
}: {
  detached?: boolean;
  rows: readonly VirtualTranscriptRow[];
  renderRow: (index: number) => ReactNode;
  resetKey: string;
  onFollowChange: (follow: boolean) => void;
  onNearStart?: () => void;
  label: string;
}) {
  const viewportRef = useRef<HTMLDivElement>(null);
  const trackRef = useRef<HTMLDivElement>(null);
  const [view, setView] = useState<View>(() => freshState(resetKey, rows));
  const state = reconcile(view, resetKey, rows);
  if (state !== view) setView(state);

  const { layout } = state;
  const { start, end, paddingTop, paddingBottom } = visibleWindow(state);

  const liveRef = useRef({ state, paddingTop, onFollowChange, onNearStart });
  const engineRef = useRef<Engine>({
    lastTop: 0,
    pendingTop: null,
    cancelEcho: null,
    nearStartFired: false,
    observed: new Set(),
    observer: null,
    measure: () => {},
  });
  const commit = (next: View) => {
    liveRef.current.state = next;
    setView(next);
  };

  useLayoutEffect(() => {
    const prev = liveRef.current;
    liveRef.current = { state, paddingTop, onFollowChange, onNearStart };
    const viewport = viewportRef.current;
    const track = trackRef.current;
    const engine = engineRef.current;
    if (!viewport || !track) return;

    if (prev.state.resetKey !== resetKey) {
      engine.nearStartFired = false;
      clearPending(engine);
      if (!prev.state.follow) onFollowChange(true);
    }

    engine.measure = (nodes = queryRows(track)) => {
      let current = liveRef.current.state;
      const nextViewport = viewport.clientHeight > 0 ? viewport.clientHeight : 0;
      let merged: Map<string, number> | null = null;
      for (const el of nodes) {
        const key = el.dataset.rowKey;
        if (key === undefined || !current.layout.keys.has(key)) continue;
        const h = el.getBoundingClientRect().height || el.offsetHeight;
        if (!Number.isFinite(h) || h < 0 || (h === 0 && nextViewport === 0)) continue;
        const old = current.heights.get(key);
        if (old !== undefined && Math.abs(old - h) < 0.1) continue;
        (merged ??= new Map(current.heights)).set(key, h);
      }
      if (merged || nextViewport !== current.viewport) {
        const heights = merged ?? current.heights;
        const nextLayout = merged ? buildLayout(current.rows, heights) : current.layout;
        current = settle({ ...current, heights, layout: nextLayout, viewport: nextViewport });
        commit(current);
      }
      if (current.follow) {
        writeScrollTop(viewport, engine, viewport.scrollHeight - viewport.clientHeight);
        return;
      }
      const { anchor, layout: curLayout } = current;
      const index = anchor ? locate(curLayout, anchor.key) : -1;
      if (!anchor || index < 0) return;
      const flowRows = nodes.filter((node) => !node.hasAttribute('data-virtual-pinned'));
      if (viewport.clientHeight > 0 && hasGeometry(track, flowRows, liveRef.current.paddingTop)) {
        const el = flowRows.find((n) => n.dataset.rowKey === anchor.key || n.dataset.previewKey === anchor.key);
        if (el) {
          const delta = el.getBoundingClientRect().top - viewport.getBoundingClientRect().top - anchor.offset;
          if (Math.abs(delta) >= 0.5) writeScrollTop(viewport, engine, viewport.scrollTop + delta);
          return;
        }
      }
      const target = clampTop((curLayout.offsets[index] ?? 0) - anchor.offset, curLayout.total, current.viewport);
      writeScrollTop(viewport, engine, target);
    };

    const nodes = queryRows(track);
    if (typeof ResizeObserver !== 'undefined') {
      if (!engine.observer) {
        engine.observer = new ResizeObserver(() => engine.measure());
        engine.observer.observe(viewport);
      }
      const mounted = new Set<Element>(nodes);
      for (const el of engine.observed) {
        if (!mounted.has(el)) {
          engine.observer.unobserve(el);
          engine.observed.delete(el);
        }
      }
      for (const el of mounted) {
        if (!engine.observed.has(el)) {
          engine.observer.observe(el);
          engine.observed.add(el);
        }
      }
    }
    engine.measure(nodes);
  });

  useLayoutEffect(() => {
    const viewport = viewportRef.current;
    const engine = engineRef.current;
    const controller = new AbortController();
    const { signal } = controller;
    const clear = () => clearPending(engine);
    const onPointerDown = (event: globalThis.PointerEvent) => {
      if (event.target === viewport) clear();
    };
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      const target = event.target;
      const editable =
        target instanceof HTMLElement &&
        (target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName));
      if (editable || !SCROLL_KEYS.has(event.key) || (event.key === ' ' && target !== viewport)) return;
      clear();
    };
    const onMeasure = () => engine.measure();

    viewport?.addEventListener('wheel', clear, { passive: true, signal });
    viewport?.addEventListener('touchmove', clear, { passive: true, signal });
    viewport?.addEventListener('pointerdown', onPointerDown, { signal });
    viewport?.addEventListener('keydown', onKeyDown, { signal });
    viewport?.addEventListener('toggle', onMeasure, { capture: true, signal });
    window.addEventListener('resize', onMeasure, { signal });
    return () => {
      controller.abort();
      clearPending(engine);
      engine.observer?.disconnect();
      engine.observer = null;
      engine.observed.clear();
    };
  }, []);

  function handleScroll(): void {
    const viewport = viewportRef.current;
    const track = trackRef.current;
    if (!viewport || !track) return;

    const engine = engineRef.current;
    const currentTop = viewport.scrollTop;
    const previousTop = engine.lastTop;
    const isEcho = engine.pendingTop !== null && Math.abs(currentTop - engine.pendingTop) <= 1;
    clearPending(engine);
    engine.lastTop = currentTop;
    if (isEcho) return;

    const { state: current, paddingTop: topPad } = liveRef.current;
    const atBottom = !detached && viewport.scrollHeight - currentTop - viewport.clientHeight < FOLLOW_THRESHOLD;
    let anchor: Anchor | null = null;
    if (!atBottom && current.rows.length > 0 && viewport.clientHeight > 0) {
      const flowRows = queryRows(track, ':not([data-virtual-pinned])');
      if (hasGeometry(track, flowRows, topPad)) {
        const { top: viewTop, bottom: viewBottom } = viewport.getBoundingClientRect();
        for (const node of flowRows) {
          const key = node.dataset.rowKey;
          const index = key !== undefined ? (current.layout.keys.get(key) ?? -1) : -1;
          if (index < 0 || !isAnchorable(current.rows[index])) continue;
          const rect = node.getBoundingClientRect();
          if (rect.bottom > viewTop && rect.top < viewBottom) {
            anchor = makeAnchor(current.rows, index, rect.top - viewTop);
            break;
          }
        }
      }
    }
    const next: View = {
      ...current,
      viewport: viewport.clientHeight > 0 ? viewport.clientHeight : current.viewport,
      scrollTop: currentTop,
      follow: atBottom,
      anchor: atBottom ? null : (anchor ?? anchorAt(current, currentTop)),
    };
    commit(next);

    if (atBottom !== current.follow) liveRef.current.onFollowChange(atBottom);
    if (currentTop > NEAR_START_THRESHOLD || previousTop > NEAR_START_THRESHOLD) engine.nearStartFired = false;
    if (currentTop <= NEAR_START_THRESHOLD && currentTop < previousTop && !engine.nearStartFired) {
      engine.nearStartFired = true;
      liveRef.current.onNearStart?.();
    }
  }

  function syncFocus(target: EventTarget | null): void {
    const viewport = viewportRef.current;
    const row = target instanceof Element ? target.closest('[data-row-key]') : null;
    const focusedKey = viewport && row && viewport.contains(row) ? row.getAttribute('data-row-key') : null;
    const current = liveRef.current.state;
    if (current.focusedKey !== focusedKey) commit({ ...current, focusedKey });
  }

  const focusedIndex = state.focusedKey !== null ? locate(layout, state.focusedKey) : -1;
  const indices: number[] = [];
  if (focusedIndex >= 0 && focusedIndex < start) indices.push(focusedIndex);
  for (let i = start; i < end; i += 1) indices.push(i);
  if (focusedIndex >= end) indices.push(focusedIndex);

  return (
    <div
      ref={viewportRef}
      role="log"
      data-sentry-block=""
      aria-label={label}
      className="scroll-thin h-full min-h-0 overflow-y-auto overscroll-contain"
      style={{ overflowAnchor: 'none' }}
      onScroll={handleScroll}
      onFocusCapture={(event: FocusEvent<HTMLDivElement>) => syncFocus(event.target)}
      onBlurCapture={(event: FocusEvent<HTMLDivElement>) => syncFocus(event.relatedTarget)}
    >
      <div className="mx-auto w-full max-w-3xl px-4 sm:px-6">
        <div
          ref={trackRef}
          className="relative flex flex-col gap-4"
          style={{ minHeight: layout.total, paddingTop, paddingBottom }}
        >
          {indices.map((index) => {
            const row = state.rows[index];
            if (!row) return null;
            const pinned = index < start || index >= end;
            return (
              <div
                key={`${state.resetKey}\0${row.key}`}
                data-row-key={row.key}
                data-preview-key={row.previewKey}
                data-virtual-pinned={pinned ? '' : undefined}
                style={
                  pinned ? { position: 'absolute', top: layout.offsets[index] ?? 0, left: 0, right: 0 } : undefined
                }
              >
                {renderRow(index)}
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
}
