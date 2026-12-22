import { cva, type VariantProps } from 'class-variance-authority'
import { useState, type ReactNode, type Ref } from 'react'
import { cn } from './cn'

export const avatarVariants = cva(
  'relative inline-flex shrink-0 items-center justify-center overflow-hidden bg-avatar-bg font-medium text-ink-2 select-none',
  {
    variants: {
      size: {
        xs: 'size-6 text-[10px]',
        sm: 'size-8 text-[12px]',
        md: 'size-9 text-[13px]',
        lg: 'size-11 text-[14.5px]',
        xl: 'size-14 text-[17px]',
      },
      shape: {
        circle: 'rounded-full',
        square: 'rounded-xl',
      },
    },
    defaultVariants: {
      size: 'md',
      shape: 'circle',
    },
  },
)

export interface AvatarProps extends VariantProps<typeof avatarVariants> {
  readonly src?: string | null
  /** Full display name used for 2-character initials fallback and default `alt`. */
  readonly name?: string | null
  readonly alt?: string
  /** Custom fallback node replacing automatic initials when `src` is missing or broken. */
  readonly fallback?: ReactNode
  readonly className?: string
  readonly ref?: Ref<HTMLSpanElement>
}

function getInitials(name?: string | null): string {
  const trimmed = name?.trim()
  if (!trimmed) return '?'
  const parts = trimmed.split(/\s+/).filter(Boolean)
  if (parts.length >= 2) {
    const first = Array.from(parts[0] ?? '')[0] ?? ''
    const second = Array.from(parts[1] ?? '')[0] ?? ''
    return (first + second).toUpperCase()
  }
  const chars = Array.from(trimmed)
  return chars.slice(0, 2).join('').toUpperCase()
}

export function Avatar({
  src,
  name,
  alt,
  size = 'md',
  shape = 'circle',
  fallback,
  className,
  ref,
}: AvatarProps) {
  const [failedSrc, setFailedSrc] = useState<string | null>(null)
  const trimmedSrc = src?.trim() || ''
  const showImage = Boolean(trimmedSrc) && failedSrc !== trimmedSrc
  const accessibleName = alt ?? name ?? undefined

  return (
    <span
      ref={ref}
      role={showImage ? undefined : 'img'}
      aria-label={showImage ? undefined : accessibleName}
      data-slot="avatar"
      className={cn(avatarVariants({ size, shape }), className)}
    >
      {showImage ? (
        <img
          src={trimmedSrc}
          alt={accessibleName ?? ''}
          onError={() => setFailedSrc(trimmedSrc)}
          className="size-full object-cover"
        />
      ) : (
        <span aria-hidden="true" className="leading-none">
          {fallback ?? getInitials(name)}
        </span>
      )}
    </span>
  )
}
