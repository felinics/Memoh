import { Tabs as BaseTabs } from '@base-ui/react/tabs';
import { useCallback, useEffect, useLayoutEffect, useRef, type ReactNode } from 'react';
import { cn, prefersReducedMotion } from './cn';

export interface TabItem<T extends string = string> {
  readonly value: T;
  readonly label: ReactNode;
  readonly disabled?: boolean;
}

export type SegmentedTabsSize = 'sm' | 'md' | 'lg';

export interface SegmentedTabsProps<T extends string = string> {
  readonly value: T;
  readonly onValueChange: (value: T) => void;
  readonly items: readonly TabItem<T>[];
  readonly size?: SegmentedTabsSize;
  readonly fullWidth?: boolean;
  readonly disabled?: boolean;
  readonly className?: string;
  readonly 'aria-label'?: string;
}

const TAB_SIZE_CLASS: Record<SegmentedTabsSize, string> = {
  sm: 'h-6 px-2 text-[12.5px]',
  md: 'h-7 px-3 text-[14px] leading-5',
  lg: 'h-8 gap-1.5 px-3 text-[14px] leading-5',
};

/**
 * Borderless full-pill segmented control with a spring-animated sliding indicator.
 * Renders the initial indicator placement immediately without sweep-in, respects
 * `prefers-reduced-motion`, and degrades safely when `ResizeObserver` is unavailable.
 */
export function SegmentedTabs<T extends string = string>({
  value,
  onValueChange,
  items,
  size = 'md',
  fullWidth = false,
  disabled = false,
  className,
  'aria-label': ariaLabel,
}: SegmentedTabsProps<T>) {
  const listRef = useRef<HTMLDivElement>(null);
  const thumbRef = useRef<HTMLSpanElement>(null);
  const tabElementsRef = useRef(new Map<string, HTMLElement>());
  const activeElementRef = useRef<HTMLElement | null>(null);
  const hasPlacedRef = useRef(false);
  const observerRef = useRef<ResizeObserver | null>(null);
  const frameRef = useRef<number | null>(null);

  const positionThumb = useCallback((el: HTMLElement | null) => {
    const thumb = thumbRef.current;
    if (!thumb || !el) return;

    const left = el.offsetLeft;
    const width = el.offsetWidth;
    const reduced = prefersReducedMotion();

    if (!hasPlacedRef.current || reduced) {
      hasPlacedRef.current = true;
      thumb.style.transition = 'none';
      thumb.style.translate = `${left}px 0`;
      thumb.style.width = `${width}px`;
      thumb.style.opacity = '1';
      if (!reduced && typeof requestAnimationFrame === 'function') {
        if (frameRef.current !== null && typeof cancelAnimationFrame === 'function') {
          cancelAnimationFrame(frameRef.current);
        }
        frameRef.current = requestAnimationFrame(() => {
          frameRef.current = null;
          thumb.style.removeProperty('transition');
        });
      }
      return;
    }

    thumb.style.removeProperty('transition');
    thumb.style.translate = `${left}px 0`;
    thumb.style.width = `${width}px`;
    thumb.style.opacity = '1';
  }, []);

  const layoutSyncKey = `${value}:${size}:${fullWidth ? '1' : '0'}:${items.length}`;

  useLayoutEffect(() => {
    if (!layoutSyncKey) return;
    const nextEl = tabElementsRef.current.get(value) ?? null;
    const prevEl = activeElementRef.current;
    activeElementRef.current = nextEl;
    positionThumb(nextEl);

    const observer = observerRef.current;
    if (observer && prevEl !== nextEl) {
      if (prevEl) observer.unobserve(prevEl);
      if (nextEl) observer.observe(nextEl);
    }
  }, [layoutSyncKey, positionThumb, value]);

  useEffect(() => {
    const list = listRef.current;
    if (!list) return undefined;

    if (typeof ResizeObserver === 'function') {
      const observer = new ResizeObserver(() => {
        positionThumb(activeElementRef.current);
      });
      observerRef.current = observer;
      observer.observe(list);
      if (activeElementRef.current) {
        observer.observe(activeElementRef.current);
      }
    }

    return () => {
      observerRef.current?.disconnect();
      observerRef.current = null;
      if (frameRef.current !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(frameRef.current);
        frameRef.current = null;
        hasPlacedRef.current = false;
      }
    };
  }, [positionThumb]);

  function setPressed(pressed: boolean) {
    const thumb = thumbRef.current;
    if (!thumb || disabled || prefersReducedMotion()) return;
    thumb.style.scale = pressed ? '0.97' : '1';
  }

  return (
    <BaseTabs.Root
      value={value}
      onValueChange={(next) => {
        if (disabled) return;
        const matched = items.find((item) => item.value === next && !item.disabled);
        if (matched) {
          onValueChange(matched.value);
        }
      }}
      className={fullWidth ? 'flex w-full' : 'inline-flex'}
    >
      <BaseTabs.List
        ref={listRef}
        aria-label={ariaLabel}
        onPointerDown={(event) => {
          const target = event.target instanceof HTMLElement ? event.target : null;
          setPressed(Boolean(target?.closest('[data-segment-item][data-active]')));
        }}
        onPointerUp={() => setPressed(false)}
        onPointerLeave={() => setPressed(false)}
        onPointerCancel={() => setPressed(false)}
        className={cn(
          'relative items-center gap-0.5 rounded-full bg-segment-track p-0.5 select-none',
          fullWidth ? 'grid w-full auto-cols-fr grid-flow-col' : 'inline-flex',
          disabled && 'opacity-60',
          className,
        )}
      >
        <span
          ref={thumbRef}
          aria-hidden="true"
          data-slot="segmented-thumb"
          style={{ opacity: 0 }}
          className="pointer-events-none absolute inset-y-0.5 left-0 rounded-full border border-segment-thumb-border bg-segment-thumb shadow-[var(--segment-thumb-shadow)] transition-[translate,width,scale] duration-[250ms,250ms,160ms] ease-[cubic-bezier(0.32,0.72,0,1),cubic-bezier(0.32,0.72,0,1),ease] motion-reduce:transition-none"
        />
        {items.map((item) => {
          const tabDisabled = disabled || Boolean(item.disabled);
          const isActive = item.value === value;
          return (
            <BaseTabs.Tab
              key={item.value}
              value={item.value}
              disabled={tabDisabled}
              data-segment-item=""
              ref={(node) => {
                if (node) {
                  tabElementsRef.current.set(item.value, node);
                } else {
                  tabElementsRef.current.delete(item.value);
                }
              }}
              className={cn(
                'relative z-[1] inline-flex items-center justify-center gap-1 rounded-full font-[450] whitespace-nowrap outline-none select-none before:absolute before:inset-0 before:-z-10 before:rounded-full before:transition-[scale] before:duration-200 before:ease-[cubic-bezier(0.32,0.72,0,1)] focus-visible:shadow-[0_0_0_2px_var(--segment-track),0_0_0_4px_var(--accent)] disabled:cursor-not-allowed disabled:opacity-45 data-[disabled]:cursor-not-allowed data-[disabled]:opacity-45 motion-reduce:before:transition-none',
                TAB_SIZE_CLASS[size],
                fullWidth && 'w-full min-w-0',
                isActive
                  ? 'text-ink'
                  : 'text-segment-label hover:text-segment-label-hover hover:before:bg-segment-hover active:before:scale-[0.965] active:before:bg-segment-press',
                tabDisabled ? 'cursor-not-allowed opacity-45' : 'cursor-pointer',
              )}
            >
              {item.label}
            </BaseTabs.Tab>
          );
        })}
      </BaseTabs.List>
    </BaseTabs.Root>
  );
}
