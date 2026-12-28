import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { VirtualTranscript, type VirtualTranscriptRow } from './VirtualTranscript';

const ROW_GAP = 16;

interface LayoutEnv {
  viewportHeight: number;
  heights: Map<string, number>;
  scrollTop: number;
  scrollHeightOverride: number | null;
  geometric: boolean;
  observerCallback: ResizeObserverCallback | null;
  observed: Set<Element>;
  getRows: () => VirtualTranscriptRow[];
  setRows: (next: VirtualTranscriptRow[]) => void;
  setRowHeight: (key: string, height: number) => void;
  fireResize: () => void;
  restore: () => void;
}

function makeRows(count: number, heightFn: (index: number) => number, prefix = 'r') {
  const rows: VirtualTranscriptRow[] = [];
  const heights = new Map<string, number>();
  for (let i = 0; i < count; i += 1) {
    const key = `${prefix}-${i}`;
    rows.push({ key });
    heights.set(key, heightFn(i));
  }
  return { rows, heights };
}

function computeOffsets(rows: readonly VirtualTranscriptRow[], heights: ReadonlyMap<string, number>) {
  const offsets = new Map<string, number>();
  let cursor = 0;
  for (let i = 0; i < rows.length; i += 1) {
    const row = rows[i];
    if (!row) continue;
    offsets.set(row.key, cursor);
    cursor += heights.get(row.key) ?? 96;
    if (i + 1 < rows.length) cursor += ROW_GAP;
  }
  return { offsets, total: cursor };
}

function installLayoutEnv({
  rows: initialRows,
  heights,
  viewportHeight = 400,
  geometric = true,
  withResizeObserver = true,
}: {
  rows: VirtualTranscriptRow[];
  heights: Map<string, number>;
  viewportHeight?: number;
  geometric?: boolean;
  withResizeObserver?: boolean;
}): LayoutEnv {
  let currentRows = initialRows;
  const originalClientHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientHeight');
  const originalScrollHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollHeight');
  const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'offsetHeight');
  const originalScrollTop = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollTop');
  const originalGetBoundingClientRect = Object.getOwnPropertyDescriptor(Element.prototype, 'getBoundingClientRect');
  const originalResizeObserver = globalThis.ResizeObserver;

  const env: LayoutEnv = {
    viewportHeight,
    heights,
    scrollTop: 0,
    scrollHeightOverride: null,
    geometric,
    observerCallback: null,
    observed: new Set(),
    getRows: () => currentRows,
    setRows: (next) => {
      currentRows = next;
    },
    setRowHeight: (key, height) => {
      env.heights.set(key, height);
    },
    fireResize: () => {
      if (!env.observerCallback) return;
      act(() => {
        env.observerCallback?.([], new globalThis.ResizeObserver(() => {}));
      });
    },
    restore: () => {
      if (originalClientHeight) Object.defineProperty(HTMLElement.prototype, 'clientHeight', originalClientHeight);
      if (originalScrollHeight) Object.defineProperty(HTMLElement.prototype, 'scrollHeight', originalScrollHeight);
      if (originalOffsetHeight) Object.defineProperty(HTMLElement.prototype, 'offsetHeight', originalOffsetHeight);
      if (originalScrollTop) Object.defineProperty(HTMLElement.prototype, 'scrollTop', originalScrollTop);
      if (originalGetBoundingClientRect) {
        Object.defineProperty(Element.prototype, 'getBoundingClientRect', originalGetBoundingClientRect);
      }
      Object.defineProperty(globalThis, 'ResizeObserver', {
        configurable: true,
        writable: true,
        value: originalResizeObserver,
      });
    },
  };

  Object.defineProperty(HTMLElement.prototype, 'clientHeight', {
    configurable: true,
    get() {
      return this.getAttribute('role') === 'log' ? env.viewportHeight : 0;
    },
  });

  Object.defineProperty(HTMLElement.prototype, 'scrollHeight', {
    configurable: true,
    get() {
      if (this.getAttribute('role') !== 'log') return 0;
      if (env.scrollHeightOverride !== null) return env.scrollHeightOverride;
      return computeOffsets(env.getRows(), env.heights).total;
    },
  });

  Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
    configurable: true,
    get() {
      const key = this.getAttribute('data-row-key');
      if (key !== null) return env.heights.get(key) ?? 96;
      return 0;
    },
  });

  Object.defineProperty(HTMLElement.prototype, 'scrollTop', {
    configurable: true,
    get() {
      return this.getAttribute('role') === 'log' ? env.scrollTop : 0;
    },
    set(value: number) {
      if (this.getAttribute('role') === 'log') {
        env.scrollTop = value;
      }
    },
  });

  Object.defineProperty(Element.prototype, 'getBoundingClientRect', {
    configurable: true,
    value: function getBoundingClientRect(this: Element) {
      if (this.getAttribute('role') === 'log') {
        return DOMRect.fromRect({ x: 0, y: 0, width: 640, height: env.viewportHeight });
      }
      const key = this.getAttribute('data-row-key');
      if (key !== null) {
        const height = env.heights.get(key) ?? 96;
        if (!env.geometric) {
          return DOMRect.fromRect({ x: 0, y: 0, width: 600, height });
        }
        const { offsets } = computeOffsets(env.getRows(), env.heights);
        const top = (offsets.get(key) ?? 0) - env.scrollTop;
        return DOMRect.fromRect({ x: 0, y: top, width: 600, height });
      }
      if (this.classList.contains('relative')) {
        const { total } = computeOffsets(env.getRows(), env.heights);
        return DOMRect.fromRect({ x: 0, y: -env.scrollTop, width: 600, height: total });
      }
      return DOMRect.fromRect({ x: 0, y: 0, width: 0, height: 0 });
    },
  });

  if (withResizeObserver) {
    class MockResizeObserver {
      constructor(callback: ResizeObserverCallback) {
        if (!env.observerCallback) env.observerCallback = callback;
      }
      observe(target: Element) {
        env.observed.add(target);
      }
      unobserve(target: Element) {
        env.observed.delete(target);
      }
      disconnect() {
        env.observed.clear();
      }
    }
    Object.defineProperty(globalThis, 'ResizeObserver', {
      configurable: true,
      writable: true,
      value: MockResizeObserver,
    });
  } else {
    Object.defineProperty(globalThis, 'ResizeObserver', {
      configurable: true,
      writable: true,
      value: undefined,
    });
  }

  return env;
}

function mountedKeys(viewport: HTMLElement) {
  return Array.from(viewport.querySelectorAll('[data-row-key]')).map((node) => node.getAttribute('data-row-key'));
}

function userScroll(viewport: HTMLElement, nextTop: number) {
  fireEvent.wheel(viewport);
  viewport.scrollTop = nextTop;
  fireEvent.scroll(viewport);
}

let activeEnv: LayoutEnv | null = null;

beforeEach(() => {
  activeEnv = null;
});

afterEach(() => {
  cleanup();
  activeEnv?.restore();
  activeEnv = null;
  vi.restoreAllMocks();
});

describe('VirtualTranscript', () => {
  it('renders a single log root with bounded bottom-first mounting for variable heights', () => {
    const { rows, heights } = makeRows(120, (index) => (index % 5 === 0 ? 320 : index % 3 === 0 ? 140 : 44));
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });
    const onFollowChange = vi.fn<(follow: boolean) => void>();

    render(
      <VirtualTranscript
        rows={rows}
        renderRow={(index) => <div>{rows[index]?.key}</div>}
        resetKey="conv-1"
        onFollowChange={onFollowChange}
        label="Conversation transcript"
      />,
    );

    const viewport = screen.getByRole('log', { name: 'Conversation transcript' });
    expect(viewport.hasAttribute('data-sentry-block')).toBe(true);
    expect(viewport.className).toContain('h-full');
    expect(viewport.className).toContain('min-h-0');
    expect(viewport.className).toContain('overflow-y-auto');
    expect(viewport.querySelectorAll('.overflow-y-auto').length).toBe(0);

    const track = viewport.querySelector('.flex-col');
    expect(track?.className).toContain('gap-4');

    const keys = mountedKeys(viewport);
    expect(keys.length).toBeGreaterThan(0);
    expect(keys.length).toBeLessThan(25);
    expect(keys.at(-1)).toBe('r-119');
    expect(keys).not.toContain('r-0');

    const { total } = computeOffsets(rows, heights);
    expect(activeEnv.scrollTop).toBe(total - 400);
    expect(onFollowChange).not.toHaveBeenCalled();
  });

  it('locates variable-height rows by binary search when scrolled to the middle', () => {
    const { rows, heights } = makeRows(150, (index) => (index === 75 ? 500 : index % 4 === 0 ? 220 : 60));
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });
    const onFollowChange = vi.fn<(follow: boolean) => void>();

    render(
      <VirtualTranscript
        rows={rows}
        renderRow={(index) => <div>{rows[index]?.key}</div>}
        resetKey="conv-1"
        onFollowChange={onFollowChange}
        label="Transcript"
      />,
    );

    const viewport = screen.getByRole('log');
    // Traverse downward from the top so ResizeObserver measures variable heights along the way,
    // then jump directly back from the bottom to verify cumulative-offset binary search.
    const { offsets, total } = computeOffsets(rows, heights);
    const targetTop = (offsets.get('r-75') ?? 0) + 100;
    for (let position = 0; position < targetTop; position += 350) {
      userScroll(viewport, position);
    }
    userScroll(viewport, total - 400);
    userScroll(viewport, targetTop);

    const keys = mountedKeys(viewport);
    expect(keys).toContain('r-75');
    expect(keys.length).toBeLessThan(20);
    expect(keys).not.toContain('r-0');
    expect(keys).not.toContain('r-149');
    expect(onFollowChange).toHaveBeenCalledWith(false);
  });

  it('uses the 48px threshold and resets follow state on resetKey change', () => {
    const { rows, heights } = makeRows(40, () => 80);
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });
    const onFollowChange = vi.fn<(follow: boolean) => void>();

    const view = (resetKey: string, currentRows = rows) => (
      <VirtualTranscript
        rows={currentRows}
        renderRow={(index) => <div>{currentRows[index]?.key}</div>}
        resetKey={resetKey}
        onFollowChange={onFollowChange}
        label="Transcript"
      />
    );

    const { rerender } = render(view('conv-1'));
    const viewport = screen.getByRole('log');
    const bottom = computeOffsets(rows, heights).total - 400;

    userScroll(viewport, bottom - 47);
    expect(onFollowChange).not.toHaveBeenCalled();

    userScroll(viewport, bottom - 48);
    expect(onFollowChange).toHaveBeenLastCalledWith(false);

    userScroll(viewport, bottom - 47);
    expect(onFollowChange).toHaveBeenLastCalledWith(true);

    userScroll(viewport, 200);
    expect(onFollowChange).toHaveBeenLastCalledWith(false);

    const nextRows = rows.slice(0, 30);
    activeEnv.setRows(nextRows);
    rerender(view('conv-2', nextRows));

    expect(onFollowChange).toHaveBeenLastCalledWith(true);
    expect(activeEnv.scrollTop).toBe(computeOffsets(nextRows, heights).total - 400);
  });

  it('compensates scrollTop on prepend, resize above anchor, and reorder', () => {
    const { rows, heights } = makeRows(60, () => 100);
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });
    const onFollowChange = vi.fn<(follow: boolean) => void>();
    const onNearStart = vi.fn<() => void>();

    const view = (currentRows: VirtualTranscriptRow[]) => (
      <VirtualTranscript
        rows={currentRows}
        renderRow={(index) => <div>{currentRows[index]?.key}</div>}
        resetKey="conv-1"
        onFollowChange={onFollowChange}
        onNearStart={onNearStart}
        label="Transcript"
      />
    );

    const { rerender } = render(view(rows));
    const viewport = screen.getByRole('log');
    const initialOffsets = computeOffsets(rows, heights).offsets;
    const targetTop = (initialOffsets.get('r-30') ?? 0) + 25;
    userScroll(viewport, targetTop);
    const anchorKey = mountedKeys(viewport).find((key) => {
      if (!key) return false;
      const el = viewport.querySelector(`[data-row-key="${key}"]`);
      if (!el) return false;
      const rect = el.getBoundingClientRect();
      return rect.bottom > 0 && rect.top < 400;
    });
    expect(anchorKey).toBeTruthy();
    const anchorTopBefore = viewport.querySelector(`[data-row-key="${anchorKey}"]`)?.getBoundingClientRect().top;

    const prepended = makeRows(10, () => 100, 'old');
    for (const [key, height] of prepended.heights) heights.set(key, height);
    const withOlder = [...prepended.rows, ...rows];
    activeEnv.setRows(withOlder);
    rerender(view(withOlder));

    expect(viewport.querySelector(`[data-row-key="${anchorKey}"]`)?.getBoundingClientRect().top).toBe(anchorTopBefore);
    expect(mountedKeys(viewport)).toContain(anchorKey);
    expect(onNearStart).not.toHaveBeenCalled();

    const beforeResizeTop = activeEnv.scrollTop;
    activeEnv.setRowHeight('r-29', 260);
    activeEnv.fireResize();
    expect(activeEnv.scrollTop).toBe(beforeResizeTop + 160);
    expect(viewport.querySelector(`[data-row-key="${anchorKey}"]`)?.getBoundingClientRect().top).toBe(anchorTopBefore);

    const reordered = [...withOlder.slice(0, 10), ...withOlder.slice(10).toReversed()];
    activeEnv.setRows(reordered);
    rerender(view(reordered));

    expect(viewport.querySelector(`[data-row-key="${anchorKey}"]`)?.getBoundingClientRect().top).toBe(anchorTopBefore);
    expect(mountedKeys(viewport)).toContain(anchorKey);
  });

  it('hands off anchor across previewKey rename and falls back to parentKey or neighbor on delete', () => {
    const rows: VirtualTranscriptRow[] = [
      { key: 'g-0' },
      { key: 'c-1', parentKey: 'g-0' },
      { key: 'c-2', parentKey: 'g-0' },
      { key: 'p-1' },
      { key: 'n-1' },
      { key: 'n-2' },
    ];
    const heights = new Map<string, number>([
      ['g-0', 180],
      ['c-1', 160],
      ['c-2', 160],
      ['p-1', 200],
      ['n-1', 180],
      ['n-2', 180],
    ]);
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 300 });
    const onFollowChange = vi.fn<(follow: boolean) => void>();

    const view = (currentRows: VirtualTranscriptRow[]) => (
      <VirtualTranscript
        rows={currentRows}
        renderRow={(index) => <div>{currentRows[index]?.key}</div>}
        resetKey="conv-1"
        onFollowChange={onFollowChange}
        label="Transcript"
      />
    );

    const { rerender } = render(view(rows));
    const viewport = screen.getByRole('log');
    const initialOffsets = computeOffsets(rows, heights).offsets;
    userScroll(viewport, (initialOffsets.get('p-1') ?? 0) + 30);

    const renamed: VirtualTranscriptRow[] = rows.map((row) =>
      row.key === 'p-1' ? { key: 'm-1', previewKey: 'p-1' } : row,
    );
    heights.set('m-1', 200);
    activeEnv.setRows(renamed);
    rerender(view(renamed));
    expect(activeEnv.scrollTop).toBe((computeOffsets(renamed, heights).offsets.get('m-1') ?? 0) + 30);

    const withoutM1 = renamed.filter((row) => row.key !== 'm-1');
    activeEnv.setRows(withoutM1);
    rerender(view(withoutM1));
    expect(activeEnv.scrollTop).toBe(computeOffsets(withoutM1, heights).offsets.get('n-1'));

    userScroll(viewport, (computeOffsets(withoutM1, heights).offsets.get('c-1') ?? 0) + 10);
    const collapsed = withoutM1.filter((row) => row.key !== 'c-1' && row.key !== 'c-2');
    activeEnv.setRows(collapsed);
    rerender(view(collapsed));
    expect(activeEnv.scrollTop).toBe(computeOffsets(collapsed, heights).offsets.get('g-0'));
  });

  it('keeps a focused row mounted and focused when scrolled outside the visible window', () => {
    const { rows, heights } = makeRows(80, () => 100);
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });

    render(
      <VirtualTranscript
        rows={rows}
        renderRow={(index) => {
          const row = rows[index];
          return <button type="button">{row?.key}</button>;
        }}
        resetKey="conv-1"
        onFollowChange={vi.fn<(follow: boolean) => void>()}
        label="Transcript"
      />,
    );

    const viewport = screen.getByRole('log');
    userScroll(viewport, 0);
    const button = screen.getByRole('button', { name: 'r-1' });
    act(() => {
      button.focus();
    });
    expect(document.activeElement).toBe(button);

    userScroll(viewport, computeOffsets(rows, heights).total - 400);
    expect(document.activeElement).toBe(button);
    expect(viewport.querySelector('[data-row-key="r-1"]')?.hasAttribute('data-virtual-pinned')).toBe(true);

    act(() => {
      button.blur();
    });
    expect(viewport.querySelector('[data-row-key="r-1"]')).toBeNull();
  });

  it('fires onNearStart only on upward user scroll entering the top zone, once per entry', () => {
    const { rows, heights } = makeRows(50, () => 100);
    activeEnv = installLayoutEnv({ rows, heights, viewportHeight: 400 });
    const onNearStart = vi.fn<() => void>();

    const view = (currentRows: VirtualTranscriptRow[]) => (
      <VirtualTranscript
        rows={currentRows}
        renderRow={(index) => <div>{currentRows[index]?.key}</div>}
        resetKey="conv-1"
        onFollowChange={vi.fn<(follow: boolean) => void>()}
        onNearStart={onNearStart}
        label="Transcript"
      />
    );

    const { rerender } = render(view(rows));

    const viewport = screen.getByRole('log');
    expect(onNearStart).not.toHaveBeenCalled();

    userScroll(viewport, 300);
    expect(onNearStart).not.toHaveBeenCalled();

    userScroll(viewport, 80);
    expect(onNearStart).toHaveBeenCalledTimes(1);

    userScroll(viewport, 20);
    userScroll(viewport, 0);
    expect(onNearStart).toHaveBeenCalledTimes(1);

    // Moving downward inside the near-start zone must not re-fire.
    userScroll(viewport, 60);
    expect(onNearStart).toHaveBeenCalledTimes(1);

    // Leaving and re-entering upward fires again.
    userScroll(viewport, 250);
    userScroll(viewport, 70);
    expect(onNearStart).toHaveBeenCalledTimes(2);

    // Programmatic scroll compensation landing near the top (with browser echo scroll event) must not re-fire.
    const row4Offset = computeOffsets(rows, heights).offsets.get('r-4') ?? 0;
    userScroll(viewport, row4Offset);
    const trimmed = rows.slice(4);
    activeEnv.setRows(trimmed);
    rerender(view(trimmed));
    expect(activeEnv.scrollTop).toBe(0);
    fireEvent.scroll(viewport);
    expect(onNearStart).toHaveBeenCalledTimes(2);
  });

  it('falls back cleanly when viewport height is initially zero and ResizeObserver is unavailable', () => {
    const { rows, heights } = makeRows(80, () => 100);
    activeEnv = installLayoutEnv({
      rows,
      heights,
      viewportHeight: 0,
      geometric: false,
      withResizeObserver: false,
    });

    const { rerender } = render(
      <VirtualTranscript
        rows={rows}
        renderRow={(index) => (
          <details>
            <summary>{rows[index]?.key}</summary>
            <div>Details</div>
          </details>
        )}
        resetKey="conv-1"
        onFollowChange={vi.fn<(follow: boolean) => void>()}
        label="Transcript"
      />,
    );

    const viewport = screen.getByRole('log');
    const keys = mountedKeys(viewport);
    expect(keys.length).toBeGreaterThan(0);
    expect(keys.length).toBeLessThan(25);
    expect(keys.at(-1)).toBe('r-79');

    // Toggle inside a row triggers re-measurement even without ResizeObserver.
    activeEnv.setRowHeight('r-78', 240);
    const details = viewport.querySelector('[data-row-key="r-78"] details');
    if (details) {
      fireEvent(details, new Event('toggle', { bubbles: false }));
    }

    const withMore = [...makeRows(5, () => 100, 'older').rows, ...rows];
    activeEnv.setRows(withMore);
    rerender(
      <VirtualTranscript
        rows={withMore}
        renderRow={(index) => (
          <details>
            <summary>{withMore[index]?.key}</summary>
            <div>Details</div>
          </details>
        )}
        resetKey="conv-1"
        onFollowChange={vi.fn<(follow: boolean) => void>()}
        label="Transcript"
      />,
    );
    expect(mountedKeys(viewport).at(-1)).toBe('r-79');
  });
});
