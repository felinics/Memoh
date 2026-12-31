import type { ReactNode, RefCallback } from 'react'
import { createPortal } from 'react-dom'
import type { SidebarCrossSlot } from './geometry'

export interface SidebarDragOverlayProps {
  readonly attachOverlay: RefCallback<HTMLDivElement>
  readonly left: number
  readonly top: number
  readonly width: number
  readonly children: ReactNode
}

export function SidebarDragOverlay({ attachOverlay, left, top, width, children }: SidebarDragOverlayProps) {
  if (typeof document === 'undefined') return null
  return createPortal(
    <div
      ref={attachOverlay}
      aria-hidden="true"
      className="pointer-events-none fixed z-50 rounded-xl bg-raised shadow-[var(--menu-shadow)] ring-1 ring-line-strong"
      style={{ left, top, width, willChange: 'transform' }}
    >
      {children}
    </div>,
    document.body,
  )
}

export function SidebarDragDashedSlot({ slot }: { readonly slot: SidebarCrossSlot }) {
  return (
    <div
      aria-hidden="true"
      className="pointer-events-none absolute right-0 left-0 rounded-xl border border-dashed border-line-strong/60"
      style={{ top: slot.topPx, height: slot.height }}
    />
  )
}
