import { cn } from '@memohai/ui'
import { Zap } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { supermarketArtifactIconUrl } from '@/data'
import { useTheme } from '@/shared/theme'
import { handleDarkIconLoad, useShouldInvertDarkIcon } from './dark-icon-contrast'

export interface SkillIconAssetSpec {
  readonly digest?: string
  readonly content_type?: string
  readonly size?: number
}

export interface SkillIconSpec {
  readonly brand_color?: string
  readonly card?: SkillIconAssetSpec
  readonly detail?: SkillIconAssetSpec
  readonly dark?: SkillIconAssetSpec
}

const SHA256_HEX_RE = /^[a-f0-9]{64}$/

function resolveArtifactUrl(digest: string | null | undefined): string {
  const trimmed = digest?.trim() ?? ''
  if (!trimmed || !SHA256_HEX_RE.test(trimmed)) return ''
  return supermarketArtifactIconUrl(trimmed)
}

export interface SkillIconProps {
  /** Supermarket icon descriptor (`card`, `detail`, `dark`). */
  readonly icon?: SkillIconSpec | null
  /** Optional direct SHA-256 icon artifact digest when a full `icon` descriptor is absent. */
  readonly digest?: string | null
  readonly variant?: 'card' | 'detail'
  readonly className?: string
  readonly fallback?: ReactNode
}

export function SkillIcon({
  icon,
  digest,
  variant = 'card',
  className,
  fallback,
}: SkillIconProps) {
  const { isDark } = useTheme()
  const [failedUrl, setFailedUrl] = useState('')

  const primaryAsset =
    variant === 'detail'
      ? (icon?.detail ?? icon?.card)
      : (icon?.card ?? icon?.detail)
  const lightImageUrl = resolveArtifactUrl(primaryAsset?.digest ?? digest)
  const darkImageUrl = resolveArtifactUrl(icon?.dark?.digest)
  const activeImageUrl = isDark && darkImageUrl ? darkImageUrl : lightImageUrl

  const invertInDark = useShouldInvertDarkIcon(!darkImageUrl ? activeImageUrl : null)
  const showImage = Boolean(activeImageUrl) && failedUrl !== activeImageUrl

  const frameClass = variant === 'detail' ? 'size-8' : 'size-5'
  const fallbackClass = variant === 'detail' ? 'size-8 text-ink-3' : 'size-4 text-ink-3'

  if (!showImage) {
    if (fallback !== undefined) return <>{fallback}</>
    return <Zap aria-hidden="true" className={cn('shrink-0', fallbackClass, className)} />
  }

  return (
    <picture className={cn('block shrink-0', frameClass, className)}>
      <img
        ref={(el) => {
          if (el?.complete && !darkImageUrl) {
            queueMicrotask(() => {
              handleDarkIconLoad(el, true, activeImageUrl)
            })
          }
        }}
        src={activeImageUrl}
        alt=""
        aria-hidden="true"
        onLoad={(event) => {
          handleDarkIconLoad(event.currentTarget, !darkImageUrl, activeImageUrl)
        }}
        onError={() => {
          setFailedUrl(activeImageUrl)
        }}
        className={cn(
          'size-full object-contain [color-scheme:light]',
          !darkImageUrl && invertInDark && 'dark:invert',
        )}
      />
    </picture>
  )
}
