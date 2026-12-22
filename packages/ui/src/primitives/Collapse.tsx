import { useEffect, useState, type ReactNode } from 'react'
import { cn } from './cn'

export interface CollapseProps {
  readonly open: boolean
  readonly id?: string
  readonly className?: string
  readonly contentClassName?: string
  /** Skip mounting children while closed (unmounts after close transition finishes). */
  readonly unmountOnClose?: boolean
  readonly children: ReactNode
}

/**
 * Smooth grid-template-rows vertical collapse (210ms open / 180ms close).
 * Sets `inert` when collapsed so hidden focusable descendants immediately leave the Tab order.
 */
export function Collapse({
  open,
  id,
  className,
  contentClassName,
  unmountOnClose = false,
  children,
}: CollapseProps) {
  const [rendered, setRendered] = useState(open)

  if (unmountOnClose && open && !rendered) {
    setRendered(true)
  }

  useEffect(() => {
    if (!unmountOnClose || open || !rendered) return
    const timer = setTimeout(() => {
      setRendered(false)
    }, 220)
    return () => clearTimeout(timer)
  }, [open, rendered, unmountOnClose])

  const shouldRenderChildren = !unmountOnClose || open || rendered

  return (
    <div
      id={id}
      data-open={open ? 'true' : 'false'}
      aria-hidden={!open || undefined}
      className={cn('ui-collapse', className)}
    >
      {/* Keep the direct grid-track child free of padding/border so 0fr always collapses to 0px. */}
      <div inert={!open || undefined}>
        {shouldRenderChildren
          ? contentClassName
            ? <div className={contentClassName}>{children}</div>
            : children
          : null}
      </div>
    </div>
  )
}
