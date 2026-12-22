import {
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  type ComponentPropsWithRef,
  type KeyboardEvent,
  type ReactNode,
} from 'react'
import { cn } from './cn'

interface SegmentedContextValue {
  readonly size: 'md' | 'sm' | 'lg'
  readonly syncActiveElement: (el: HTMLElement) => void
}

const SegmentedContext = createContext<SegmentedContextValue | null>(null)

export interface SegmentedControlProps {
  readonly label: string
  readonly size?: 'md' | 'sm' | 'lg'
  readonly className?: string
  readonly children: ReactNode
}

/**
 * Pill segmented control with an animated sliding thumb.
 * First placement renders instantly (no sweep-in); subsequent changes and label resizes glide
 * smoothly via ResizeObserver without re-rendering on layout updates.
 */
export function SegmentedControl({
  label,
  size = 'md',
  className,
  children,
}: SegmentedControlProps) {
  const rootRef = useRef<HTMLDivElement>(null)
  const thumbRef = useRef<HTMLSpanElement>(null)
  const activeElRef = useRef<HTMLElement | null>(null)
  const hasPlacedRef = useRef(false)
  const observerRef = useRef<ResizeObserver | null>(null)
  const frameRef = useRef<number | null>(null)

  function positionThumb(el: HTMLElement | null) {
    const thumb = thumbRef.current
    if (!thumb || !el) return

    const left = el.offsetLeft
    const width = el.offsetWidth

    if (!hasPlacedRef.current) {
      hasPlacedRef.current = true
      thumb.style.transition = 'none'
      thumb.style.translate = `${left}px 0`
      thumb.style.width = `${width}px`
      thumb.style.opacity = '1'
      frameRef.current = requestAnimationFrame(() => {
        frameRef.current = null
        thumb.style.removeProperty('transition')
      })
      return
    }

    thumb.style.translate = `${left}px 0`
    thumb.style.width = `${width}px`
    thumb.style.opacity = '1'
  }

  function syncActiveElement(el: HTMLElement) {
    const prev = activeElRef.current
    activeElRef.current = el
    positionThumb(el)

    const observer = observerRef.current
    if (observer && prev !== el) {
      if (prev) observer.unobserve(prev)
      observer.observe(el)
    }
  }

  useEffect(() => {
    const root = rootRef.current
    if (!root) return
    const observer = new ResizeObserver(() => {
      positionThumb(activeElRef.current)
    })
    observerRef.current = observer
    observer.observe(root)
    if (activeElRef.current) {
      observer.observe(activeElRef.current)
    }
    return () => {
      observer.disconnect()
      observerRef.current = null
      if (frameRef.current !== null) {
        cancelAnimationFrame(frameRef.current)
        frameRef.current = null
        // StrictMode can replay the layout effect before the first frame restores transitions.
        hasPlacedRef.current = false
      }
    }
  }, [])

  function setPressed(pressed: boolean) {
    const thumb = thumbRef.current
    if (!thumb) return
    thumb.style.scale = pressed ? '0.97' : '1'
  }

  function handleKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight' && event.key !== 'Home' && event.key !== 'End') {
      return
    }
    const root = rootRef.current
    if (!root) return
    const items = Array.from(
      root.querySelectorAll<HTMLButtonElement>('[data-segment-item]:not(:disabled)'),
    )
    if (items.length < 2) return
    const currentIndex = items.findIndex((item) => item === document.activeElement)
    if (currentIndex === -1) return

    event.preventDefault()
    let nextIndex = currentIndex
    if (event.key === 'ArrowRight') nextIndex = (currentIndex + 1) % items.length
    else if (event.key === 'ArrowLeft') nextIndex = (currentIndex - 1 + items.length) % items.length
    else if (event.key === 'Home') nextIndex = 0
    else if (event.key === 'End') nextIndex = items.length - 1

    const nextItem = items[nextIndex]
    nextItem.focus()
    nextItem.click()
  }

  return (
    <SegmentedContext.Provider value={{ size, syncActiveElement }}>
      <div
        ref={rootRef}
        role="radiogroup"
        aria-label={label}
        onKeyDown={handleKeyDown}
        onPointerDown={(event) => {
          const target = event.target as HTMLElement | null
          setPressed(Boolean(target?.closest('[data-segment-item][data-active="true"]')))
        }}
        onPointerUp={() => setPressed(false)}
        onPointerLeave={() => setPressed(false)}
        onPointerCancel={() => setPressed(false)}
        className={cn(
          'relative inline-flex items-center gap-0.5 rounded-full bg-segment-track p-0.5 select-none',
          className,
        )}
      >
        <span
          ref={thumbRef}
          aria-hidden="true"
          style={{ opacity: 0 }}
          className="pointer-events-none absolute inset-y-0.5 left-0 rounded-full border border-segment-thumb-border bg-segment-thumb shadow-[var(--segment-thumb-shadow)] transition-[translate,width,scale] duration-[250ms,250ms,160ms] ease-[cubic-bezier(0.32,0.72,0,1),cubic-bezier(0.32,0.72,0,1),ease] motion-reduce:transition-none"
        />
        {children}
      </div>
    </SegmentedContext.Provider>
  )
}

export interface SegmentedItemProps extends ComponentPropsWithRef<'button'> {
  readonly active: boolean
  readonly size?: 'md' | 'sm' | 'lg'
}

export function SegmentedItem({
  active,
  size: sizeProp,
  className,
  children,
  type = 'button',
  ref,
  ...rest
}: SegmentedItemProps) {
  const ctx = useContext(SegmentedContext)
  const localRef = useRef<HTMLButtonElement>(null)
  const size = sizeProp ?? ctx?.size ?? 'md'

  useLayoutEffect(() => {
    if (active && localRef.current) {
      ctx?.syncActiveElement(localRef.current)
    }
  }, [active, ctx])

  function setButtonRef(node: HTMLButtonElement | null) {
    localRef.current = node
    if (typeof ref === 'function') {
      ref(node)
    } else if (ref) {
      ref.current = node
    }
  }

  return (
    <button
      ref={setButtonRef}
      type={type}
      role="radio"
      aria-checked={active}
      tabIndex={active ? 0 : -1}
      data-segment-item=""
      data-active={active ? 'true' : 'false'}
      className={cn(
        'relative z-[1] inline-flex items-center justify-center gap-1 rounded-full font-[450] whitespace-nowrap outline-none before:absolute before:inset-0 before:-z-10 before:rounded-full before:transition-[scale] before:duration-200 before:ease-[cubic-bezier(0.32,0.72,0,1)] focus-visible:shadow-[0_0_0_2px_var(--segment-track),0_0_0_4px_var(--accent)] disabled:pointer-events-none disabled:opacity-40 motion-reduce:before:transition-none',
        {
          sm: 'h-6 px-2 text-[12.5px] leading-4',
          md: 'h-7 px-3 text-[14px] leading-5',
          lg: 'h-8 gap-1.5 px-3 text-[14px] leading-5',
        }[size],
        active
          ? 'text-ink'
          : 'text-segment-label hover:text-segment-label-hover hover:before:bg-segment-hover active:before:scale-[0.965] active:before:bg-segment-press',
        className,
      )}
      {...rest}
    >
      {children}
    </button>
  )
}
