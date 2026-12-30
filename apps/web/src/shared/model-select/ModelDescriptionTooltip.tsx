import { Tooltip } from '@memohai/ui'
import type { ReactElement } from 'react'

export interface ModelDescriptionTooltipProps {
  readonly description?: string | null
  readonly side?: 'top' | 'right' | 'bottom' | 'left'
  readonly sideOffset?: number
  readonly disabled?: boolean
  readonly children: ReactElement
}

export function ModelDescriptionTooltip({
  description,
  side = 'right',
  sideOffset = 12,
  disabled = false,
  children,
}: ModelDescriptionTooltipProps) {
  const normalized = description?.trim() ?? ''
  if (!normalized || disabled) {
    return children
  }

  return (
    <Tooltip
      label={normalized}
      side={side}
      sideOffset={sideOffset}
      className="max-w-80 whitespace-pre-wrap text-left leading-relaxed"
      render={children}
    />
  )
}
