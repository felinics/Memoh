import { cn } from '@memohai/ui'
import { Package } from 'lucide-react'
import { useState } from 'react'
import { handleDarkIconLoad, useShouldInvertDarkIcon } from '@/shared/icons'

export interface DependencyIconProps {
  readonly iconUrl?: string
  readonly sizeClass?: string
  readonly fallbackClassName?: string
  readonly className?: string
}

export function DependencyIcon({
  iconUrl,
  sizeClass = 'size-5',
  fallbackClassName = 'text-ink-3',
  className,
}: DependencyIconProps) {
  const [failedUrl, setFailedUrl] = useState('')
  const src = iconUrl?.trim() ?? ''
  const shouldInvert = useShouldInvertDarkIcon(src || null)

  if (!src || failedUrl === src) {
    return <Package aria-hidden="true" className={cn('shrink-0', sizeClass, fallbackClassName, className)} />
  }

  return (
    <img
      ref={(el) => {
        if (el?.complete) {
          queueMicrotask(() => {
            handleDarkIconLoad(el, true, src)
          })
        }
      }}
      src={src}
      alt=""
      aria-hidden="true"
      onLoad={(event) => {
        handleDarkIconLoad(event.currentTarget, true, src)
      }}
      onError={() => {
        setFailedUrl(src)
      }}
      className={cn(
        'shrink-0 object-contain [color-scheme:light]',
        sizeClass,
        shouldInvert && 'dark:invert',
        className,
      )}
    />
  )
}
