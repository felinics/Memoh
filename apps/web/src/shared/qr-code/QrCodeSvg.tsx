import { Skeleton, cn } from '@memohai/ui'
import QRCode from 'qrcode'
import { useEffect, useState } from 'react'

export type QrErrorCorrectionLevel = 'L' | 'M' | 'Q' | 'H'

export interface QrCodeSvgProps {
  /** Content encoded into the QR code (e.g. `otpauth://...` or Weixin login URL). */
  readonly value: string
  /** Rendered width/height in pixels. Defaults to `208`. */
  readonly size?: number
  /** Quiet-zone margin in QR modules. Defaults to `1`. */
  readonly margin?: number
  readonly errorCorrectionLevel?: QrErrorCorrectionLevel
  readonly alt?: string
  readonly className?: string
}

interface QrRenderState {
  readonly key: string
  readonly dataUri: string
  readonly failed: boolean
}

export function QrCodeSvg({
  value,
  size = 208,
  margin = 1,
  errorCorrectionLevel = 'M',
  alt = 'QR code',
  className,
}: QrCodeSvgProps) {
  const normalizedValue = value.trim()
  const renderKey = `${normalizedValue}\u0000${margin}\u0000${errorCorrectionLevel}`
  const [renderState, setRenderState] = useState<QrRenderState | null>(null)

  useEffect(() => {
    if (!normalizedValue) return
    let cancelled = false
    // Default black-on-white QR palette with the bg-qr-paper frame keeps camera scan contrast reliable in both themes.
    void QRCode.toString(normalizedValue, {
      type: 'svg',
      margin,
      errorCorrectionLevel,
    })
      .then((svgMarkup) => {
        if (cancelled) return
        const dataUri = `data:image/svg+xml;charset=utf-8,${encodeURIComponent(svgMarkup)}`
        setRenderState({ key: renderKey, dataUri, failed: false })
      })
      .catch(() => {
        if (cancelled) return
        setRenderState({ key: renderKey, dataUri: '', failed: true })
      })

    return () => {
      cancelled = true
    }
  }, [errorCorrectionLevel, margin, normalizedValue, renderKey])

  if (!normalizedValue) return null

  const activeState = renderState?.key === renderKey ? renderState : null

  return (
    <div
      data-slot="qr-code"
      style={{ width: size, height: size }}
      className={cn(
        'inline-flex shrink-0 items-center justify-center overflow-hidden rounded-xl border border-line bg-qr-paper p-2',
        className,
      )}
    >
      {activeState?.dataUri ? (
        <img
          src={activeState.dataUri}
          alt={alt}
          width={size}
          height={size}
          draggable={false}
          className="size-full object-contain"
        />
      ) : activeState?.failed ? (
        <span className="px-2 text-center text-[12px] text-ink-3" role="img" aria-label={alt}>
          —
        </span>
      ) : (
        <Skeleton className="size-full rounded-lg" />
      )}
    </div>
  )
}
