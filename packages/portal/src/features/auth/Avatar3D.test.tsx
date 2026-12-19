import { fireEvent, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Avatar3D } from './Avatar3D';
import { AVATAR_SHAPES, DEFAULT_NEW_BOT_AVATAR } from './avatarEngine';

class MockIntersectionObserver implements IntersectionObserver {
  static instances: MockIntersectionObserver[] = [];
  readonly root: Element | Document | null = null;
  readonly rootMargin = '';
  readonly scrollMargin = '';
  readonly thresholds: readonly number[] = [];
  readonly callback: IntersectionObserverCallback;
  readonly observed = new Set<Element>();

  constructor(callback: IntersectionObserverCallback) {
    this.callback = callback;
    MockIntersectionObserver.instances.push(this);
  }

  observe(el: Element) {
    this.observed.add(el);
  }

  unobserve(el: Element) {
    this.observed.delete(el);
  }

  disconnect() {
    this.observed.clear();
  }

  takeRecords(): IntersectionObserverEntry[] {
    return [];
  }

  emit(target: Element, isIntersecting: boolean) {
    const rect: DOMRectReadOnly = {
      x: 0,
      y: 0,
      width: 40,
      height: 40,
      top: 0,
      right: 40,
      bottom: 40,
      left: 0,
      toJSON: () => ({}),
    };
    const entry: IntersectionObserverEntry = {
      boundingClientRect: rect,
      intersectionRatio: isIntersecting ? 1 : 0,
      intersectionRect: rect,
      isIntersecting,
      rootBounds: null,
      target,
      time: 0,
    };
    this.callback([entry], this);
  }
}

describe('Avatar3D performance and visibility scheduling', () => {
  let rafQueue: Map<number, FrameRequestCallback>;
  let nextRafId: number;

  function flushFrames(count: number, stepMs = 16, startNow = 1000): number {
    let now = startNow;
    let ran = 0;
    for (let i = 0; i < count; i += 1) {
      if (rafQueue.size === 0) break;
      const callbacks = Array.from(rafQueue.values());
      rafQueue.clear();
      for (const cb of callbacks) {
        cb(now);
        ran += 1;
      }
      now += stepMs;
    }
    return ran;
  }

  beforeEach(() => {
    vi.useFakeTimers();
    MockIntersectionObserver.instances = [];
    rafQueue = new Map();
    nextRafId = 1;

    vi.stubGlobal('IntersectionObserver', MockIntersectionObserver);
    vi.stubGlobal(
      'requestAnimationFrame',
      vi.fn<(cb: FrameRequestCallback) => number>((cb) => {
        const id = nextRafId++;
        rafQueue.set(id, cb);
        return id;
      }),
    );
    vi.stubGlobal(
      'cancelAnimationFrame',
      vi.fn<(id: number) => void>((id) => {
        rafQueue.delete(id);
      }),
    );
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('keeps the puff shape available and runs zero rAF frames or layout reads at rest', () => {
    expect(AVATAR_SHAPES).toContain('puff');

    const { container, unmount } = render(
      <Avatar3D
        config={{ ...DEFAULT_NEW_BOT_AVATAR, shape: 'puff' }}
        seedKey="puff-rest"
        size={40}
        isDark={false}
        clickToPoke
      />,
    );
    const svg = container.querySelector('svg');
    expect(svg).not.toBeNull();
    const rectSpy = vi.spyOn(svg!, 'getBoundingClientRect');

    const observer = MockIntersectionObserver.instances[0];
    expect(observer).toBeDefined();
    observer.emit(svg!, true);

    // Compact avatar stays completely idle with 0 rAF frames and no layout reads even after 30s.
    vi.advanceTimersByTime(30_000);
    expect(rafQueue.size).toBe(0);
    expect(globalThis.requestAnimationFrame).not.toHaveBeenCalled();
    expect(rectSpy).not.toHaveBeenCalled();

    unmount();
  });

  it('pauses ticks while off-screen and auto-unsubscribes once motion settles', () => {
    const { container, unmount } = render(
      <Avatar3D config={DEFAULT_NEW_BOT_AVATAR} seedKey="poke-vis" size={40} isDark={false} clickToPoke />,
    );
    const svg = container.querySelector('svg')!;
    const rectSpy = vi.spyOn(svg, 'getBoundingClientRect').mockReturnValue({
      left: 100,
      top: 100,
      width: 40,
      height: 40,
      right: 140,
      bottom: 140,
      x: 100,
      y: 100,
      toJSON: () => ({}),
    });

    const observer = MockIntersectionObserver.instances[0];

    // Poking while off-screen queues a deferred wake with zero active rAF frames.
    fireEvent.click(svg);
    expect(rafQueue.size).toBe(0);

    // Becoming visible immediately starts the deferred poke animation.
    observer.emit(svg, true);
    expect(rafQueue.size).toBe(1);
    expect(flushFrames(5)).toBe(5);
    // Poke without pointer hover never reads getBoundingClientRect.
    expect(rectSpy).not.toHaveBeenCalled();

    // Moving off-screen mid-animation pauses rAF immediately.
    observer.emit(svg, false);
    expect(rafQueue.size).toBe(0);

    // Re-entering resumes and settles cleanly back to 0 rAF frames.
    observer.emit(svg, true);
    expect(rafQueue.size).toBe(1);
    flushFrames(120);
    expect(rafQueue.size).toBe(0);

    // Pointer hover wakes gaze tracking and reads layout; leaving returns to rest and stops rAF.
    const pointerEnter = new MouseEvent('pointerenter', { bubbles: true, clientX: 160, clientY: 120 });
    svg.dispatchEvent(pointerEnter);
    expect(rafQueue.size).toBe(1);
    flushFrames(10, 16, 4000);
    expect(rectSpy).toHaveBeenCalledTimes(1);

    svg.dispatchEvent(new Event('pointerleave', { bubbles: true }));
    flushFrames(200, 16, 4200);
    expect(rafQueue.size).toBe(0);

    unmount();
  });

  it('schedules idle blink timers for hero avatars only while visible', () => {
    const { container, unmount } = render(
      <Avatar3D config={DEFAULT_NEW_BOT_AVATAR} seedKey="hero-blink" size={79} isDark={false} />,
    );
    const svg = container.querySelector('svg')!;
    const observer = MockIntersectionObserver.instances[0];

    // Off-screen hero schedules no idle blink.
    vi.advanceTimersByTime(30_000);
    expect(rafQueue.size).toBe(0);

    // Visible hero triggers an idle blink via setTimeout, animates it, then returns to 0 rAF.
    observer.emit(svg, true);
    expect(rafQueue.size).toBe(0);
    vi.advanceTimersByTime(25_000);
    expect(rafQueue.size).toBe(1);

    const blinkStart = performance.now();
    flushFrames(30, 16, blinkStart);
    expect(rafQueue.size).toBe(0);

    // Going off-screen cancels the next pending idle blink timer.
    observer.emit(svg, false);
    vi.advanceTimersByTime(30_000);
    expect(rafQueue.size).toBe(0);

    unmount();
  });
});
