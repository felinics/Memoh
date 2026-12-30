import { cn } from '@memohai/ui'
import { createElement, useState, type CSSProperties, type ReactNode } from 'react'
import { handleDarkIconLoad, useShouldInvertDarkIcon } from './dark-icon-contrast'
import { resolveProviderIcon } from './provider-icon-map'
import { useProviderIconSource } from './provider-icon-preload'

export interface ProviderIconProps {
  /** Built-in `@memohai/icon` key (e.g. `'openai'`, `'deepseek-color'`) or `http(s)://` URL. */
  readonly icon?: string | null
  /** Pixel number or CSS size string. Unset lets `className` size images; built-in glyphs default to `'1em'`. */
  readonly size?: string | number
  /** Paint a URL logo in monochrome (`currentColor` mask when data URL, else `dark:invert`). */
  readonly monochrome?: boolean
  /** Auto-detect dark monochrome raster/SVG URLs and apply `dark:invert` in dark theme. Defaults to `true`. */
  readonly autoDarkInvert?: boolean
  readonly className?: string
  readonly style?: CSSProperties
  /** Fallback node rendered when the icon key is unknown or the URL fails to load. */
  readonly children?: ReactNode
}

function parseNumericSize(size: string | number | undefined): number | undefined {
  if (typeof size === 'number') return size
  if (typeof size === 'string' && /^\d+(\.\d+)?$/.test(size.trim())) {
    return Number(size.trim())
  }
  return undefined
}

function RemoteProviderIcon({
  url,
  size,
  monochrome,
  autoDarkInvert,
  className,
  style,
  children,
}: {
  readonly url: string
  readonly size?: string | number
  readonly monochrome: boolean
  readonly autoDarkInvert: boolean
  readonly className?: string
  readonly style?: CSSProperties
  readonly children?: ReactNode
}) {
  const preloadedSource = useProviderIconSource(url)
  const [failedSource, setFailedSource] = useState('')
  const shouldInvert = useShouldInvertDarkIcon(
    !monochrome && autoDarkInvert && preloadedSource ? preloadedSource : null,
  )

  const numericSize = parseNumericSize(size)
  const cssSize = numericSize !== undefined ? `${numericSize}px` : size

  const maskSource =
    monochrome && typeof preloadedSource === 'string' && preloadedSource.startsWith('data:')
      ? preloadedSource
      : ''

  if (maskSource) {
    const maskValue = `url("${maskSource}")`
    const maskStyle: CSSProperties = {
      ...(cssSize ? { width: cssSize, height: cssSize } : {}),
      maskImage: maskValue,
      WebkitMaskImage: maskValue,
      maskSize: 'contain',
      WebkitMaskSize: 'contain',
      maskRepeat: 'no-repeat',
      WebkitMaskRepeat: 'no-repeat',
      maskPosition: 'center',
      WebkitMaskPosition: 'center',
      ...style,
    }
    return (
      <span
        role="img"
        aria-hidden="true"
        className={cn('inline-block shrink-0 bg-current', className)}
        style={maskStyle}
      />
    )
  }

  if (preloadedSource && preloadedSource !== failedSource) {
    const imgStyle: CSSProperties = {
      ...(cssSize ? { width: cssSize, height: cssSize } : {}),
      ...style,
    }
    const scheduleDarkCheck = (el: HTMLImageElement) => {
      if (monochrome || !autoDarkInvert) return
      if (typeof window !== 'undefined' && 'requestIdleCallback' in window) {
        window.requestIdleCallback(() => handleDarkIconLoad(el, true, preloadedSource), { timeout: 500 })
      } else {
        queueMicrotask(() => handleDarkIconLoad(el, true, preloadedSource))
      }
    }
    return (
      <img
        ref={(el) => {
          if (el?.complete) {
            scheduleDarkCheck(el)
          }
        }}
        src={preloadedSource}
        decoding="async"
        loading="lazy"
        width={numericSize}
        height={numericSize}
        alt=""
        aria-hidden="true"
        style={imgStyle}
        onLoad={(event) => {
          scheduleDarkCheck(event.currentTarget)
        }}
        onError={(event) => {
          setFailedSource(event.currentTarget.getAttribute('src') ?? preloadedSource)
        }}
        className={cn(
          'shrink-0 object-contain [color-scheme:light]',
          (monochrome || shouldInvert) && 'dark:invert',
          className,
        )}
      />
    )
  }

  const boxStyle: CSSProperties = {
    ...(cssSize ? { width: cssSize, height: cssSize } : {}),
    ...style,
  }
  return (
    <span
      aria-hidden="true"
      style={boxStyle}
      className={cn('inline-flex shrink-0 items-center justify-center [&>svg]:size-full', className)}
    >
      {children ?? null}
    </span>
  )
}

export function ProviderIcon({
  icon,
  size,
  monochrome = false,
  autoDarkInvert = true,
  className,
  style,
  children,
}: ProviderIconProps) {
  const trimmed = icon?.trim() ?? ''
  const isUrl = /^https?:\/\//i.test(trimmed)

  if (!isUrl) {
    const IconComponent = resolveProviderIcon(trimmed)
    if (IconComponent) {
      return createElement(IconComponent, {
        size: size ?? '1em',
        className: cn('shrink-0', className),
        style,
        'aria-hidden': true,
      })
    }
    return <>{children ?? null}</>
  }

  return (
    <RemoteProviderIcon
      url={trimmed}
      size={size}
      monochrome={monochrome}
      autoDarkInvert={autoDarkInvert}
      className={className}
      style={style}
    >
      {children}
    </RemoteProviderIcon>
  )
}
