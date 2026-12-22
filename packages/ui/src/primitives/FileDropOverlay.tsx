import { Upload } from 'lucide-react'
import type { CSSProperties, ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { cn } from './cn'

export interface FileDropOverlayBounds {
  readonly left: number
  readonly top: number
  readonly width: number
  readonly height: number
}

export interface FileDropOverlayProps {
  readonly active: boolean
  readonly label: ReactNode
  readonly description?: ReactNode
  readonly icon?: ReactNode
  /** Viewport rect of the aimed drop region when using full-window portal coverage. */
  readonly bounds?: FileDropOverlayBounds | null
  /** Render as `absolute inset-0` inside the nearest relative container instead of portaling to `document.body`. */
  readonly scoped?: boolean
  readonly className?: string
}

/**
 * Seam-free drag-and-drop upload overlay (zero blur, zero transition flash, pointer-events-none
 * so the underlying drop zone receives the drop event cleanly).
 */
export function FileDropOverlay({
  active,
  label,
  description,
  icon,
  bounds,
  scoped = false,
  className,
}: FileDropOverlayProps) {
  if (!active) return null

  const compact = !scoped && (bounds?.width ?? Number.POSITIVE_INFINITY) < 480
  const anchorStyle: CSSProperties | undefined =
    !scoped && bounds
      ? {
          left: `${bounds.left}px`,
          top: `${bounds.top}px`,
          width: `${bounds.width}px`,
          height: `${bounds.height}px`,
        }
      : undefined

  const overlay = (
    <div
      data-slot="file-drop-overlay"
      aria-hidden="true"
      className={cn(
        'pointer-events-none bg-page/85',
        scoped ? 'absolute inset-0 z-30 rounded-[inherit]' : 'fixed inset-0 z-[80]',
        className,
      )}
    >
      <div
        style={anchorStyle}
        className={cn(
          'absolute flex flex-col items-center justify-center px-6 text-center',
          !anchorStyle && 'inset-0',
          compact ? 'gap-2.5' : 'gap-3.5',
        )}
      >
        <span className="flex items-center justify-center text-accent">
          {icon ?? <Upload size={compact ? 34 : 42} strokeWidth={1.5} aria-hidden="true" />}
        </span>
        <span
          className={cn(
            'font-semibold text-ink',
            compact ? 'text-[15px]' : 'text-[18px]',
          )}
        >
          {label}
        </span>
        {description && (
          <span className="max-w-xs text-[13px] text-ink-2">{description}</span>
        )}
      </div>
    </div>
  )

  if (scoped || typeof document === 'undefined') {
    return overlay
  }

  return createPortal(overlay, document.body)
}
