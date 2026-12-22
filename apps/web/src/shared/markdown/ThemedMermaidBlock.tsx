import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  IconButton,
  ScrollArea,
  cn,
  useCopyFeedback,
} from '@memohai/ui'
import { Check, Copy, Maximize2, Minus, Plus, RotateCcw } from 'lucide-react'
import { useEffect, useId, useRef, useState } from 'react'
import { applyMermaidThemeToSource, useUserPreferences } from '@/data'
import { useMessages } from '@/infra/i18n'
import { useTheme } from '@/shared/theme'
import { createLruCache } from './lru-cache'
import { useNearViewport } from './viewport-observer'

const STREAMING_DEBOUNCE_MS = 260
const MIN_ZOOM = 0.5
const MAX_ZOOM = 2.5
const ZOOM_STEP = 0.25

const mermaidSvgCache = createLruCache<string>(64)
let renderSeq = 0

function parseSvgNaturalWidth(svg: SVGSVGElement): number | null {
  const viewBox = svg.getAttribute('viewBox')
  if (viewBox) {
    const parts = viewBox.trim().split(/[\s,]+/)
    const vbWidth = Number(parts[2])
    if (Number.isFinite(vbWidth) && vbWidth > 0) {
      return vbWidth
    }
  }
  const maxWidthMatch = svg.style.maxWidth.match(/^(\d+(?:\.\d+)?)px$/i)
  if (maxWidthMatch) {
    const parsed = Number(maxWidthMatch[1])
    if (Number.isFinite(parsed) && parsed > 0) {
      return parsed
    }
  }
  return null
}

function mountMermaidSvg(container: HTMLDivElement, svgMarkup: string, scale = 1): void {
  const doc = new DOMParser().parseFromString(svgMarkup, 'image/svg+xml')
  if (doc.querySelector('parsererror')) {
    container.replaceChildren()
    return
  }
  const svgEl = doc.documentElement
  if (svgEl && svgEl.nodeName.toLowerCase() === 'svg') {
    const imported = document.importNode(svgEl, true)
    if (imported instanceof SVGSVGElement) {
      const naturalWidth = parseSvgNaturalWidth(imported)
      if (naturalWidth) {
        const maxWidthPx = Math.round(naturalWidth * scale * 100) / 100
        imported.style.width = '100%'
        imported.style.maxWidth = `min(100%, ${maxWidthPx}px)`
      } else {
        imported.style.maxWidth = '100%'
      }
      imported.style.height = 'auto'
    }
    container.replaceChildren(imported)
  }
}

function MermaidSvgView({
  svg,
  neutral,
  widthPercent,
  onMeasuredHeight,
  className,
}: {
  readonly svg: string
  readonly neutral: boolean
  readonly widthPercent?: number
  readonly onMeasuredHeight?: (height: number) => void
  readonly className?: string
}) {
  const hostRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const container = hostRef.current
    if (!container) return
    mountMermaidSvg(container, svg, widthPercent !== undefined ? widthPercent / 100 : 1)
    if (onMeasuredHeight) {
      const h = Math.round(container.getBoundingClientRect().height)
      if (h > 0) onMeasuredHeight(h)
    }
    return () => {
      container.replaceChildren()
    }
  }, [svg, widthPercent, onMeasuredHeight])

  return (
    <div
      ref={hostRef}
      data-mermaid-neutral={neutral ? 'true' : undefined}
      style={widthPercent !== undefined ? { width: `${widthPercent}%` } : undefined}
      className={cn('memoh-mermaid-preview', className)}
    />
  )
}

export interface ThemedMermaidBlockProps {
  readonly code: string
  readonly isStreaming?: boolean
  readonly className?: string
}

/**
 * Wheel-safe Mermaid diagram block:
 * - Zero inline wheel/touch/panZoom capture so scrolling over diagrams scrolls the transcript natively
 * - Viewport-gated via shared IntersectionObserver, backed by an LRU SVG cache, and preserves
 *   measured height when off-screen so scrolling incurs 0px layout shift
 * - Neutral semantic-token styling when mermaidTheme === 'auto' (Memoh 1.0 parity)
 * - Fullscreen Dialog with layout-accurate zoom controls for detailed inspection
 */
export function ThemedMermaidBlock({
  code,
  isStreaming = false,
  className,
}: ThemedMermaidBlockProps) {
  const m = useMessages()
  const { isDark } = useTheme()
  const { mermaidTheme } = useUserPreferences()
  const { copied, copy } = useCopyFeedback(1500)
  const baseId = useId().replace(/[^a-zA-Z0-9_-]/g, '')

  const wrapperRef = useRef<HTMLDivElement>(null)
  const isNearViewport = useNearViewport(wrapperRef, isStreaming)
  const [fullscreenOpen, setFullscreenOpen] = useState(false)
  const [zoom, setZoom] = useState(1)
  const [preservedHeight, setPreservedHeight] = useState<number | null>(null)
  const [rendered, setRendered] = useState<{
    readonly key: string
    readonly themeKey: string
    readonly svg: string
  } | null>(null)

  const trimmedCode = code.trim()
  const resolvedMermaidTheme =
    mermaidTheme === 'auto' ? (isDark ? 'dark' : 'default') : mermaidTheme
  const themeKey = `${mermaidTheme}\0${resolvedMermaidTheme}`
  const cacheKey = `${themeKey}\0${trimmedCode}`

  const exactSvg = isNearViewport
    ? (rendered?.key === cacheKey ? rendered.svg : mermaidSvgCache.peek(cacheKey))
    : undefined

  // While streaming, keep the last valid diagram of the same theme until updated syntax parses
  const activeSvg = exactSvg
    ?? (isNearViewport && isStreaming && rendered?.themeKey === themeKey ? rendered.svg : undefined)

  useEffect(() => {
    if (!isNearViewport || !trimmedCode) return
    if (mermaidSvgCache.peek(cacheKey) !== undefined) return

    let cancelled = false
    const runRender = () => {
      renderSeq += 1
      const renderId = `memoh-mmd-${baseId}-${renderSeq}`
      const source = applyMermaidThemeToSource(trimmedCode, mermaidTheme)
      void import('@streamdown/mermaid')
        .then(({ mermaid }) => {
          if (cancelled) return null
          return mermaid
            .getMermaid({ theme: resolvedMermaidTheme, securityLevel: 'strict' })
            .render(renderId, source)
        })
        .then((result) => {
          if (cancelled || !result) return
          if (!isStreaming) {
            mermaidSvgCache.set(cacheKey, result.svg)
          }
          setRendered({ key: cacheKey, themeKey, svg: result.svg })
        })
        .catch(() => {
          // Mermaid appends temporary sandbox nodes to document.body on parse failure
          document.getElementById(`d${renderId}`)?.remove()
          document.getElementById(renderId)?.remove()
        })
    }

    if (isStreaming) {
      const timer = setTimeout(runRender, STREAMING_DEBOUNCE_MS)
      return () => {
        cancelled = true
        clearTimeout(timer)
      }
    }

    runRender()
    return () => {
      cancelled = true
    }
  }, [baseId, cacheKey, isNearViewport, isStreaming, mermaidTheme, resolvedMermaidTheme, themeKey, trimmedCode])

  const useNeutralTokens = mermaidTheme === 'auto'
  const fullscreenSvg = activeSvg ?? mermaidSvgCache.peek(cacheKey) ?? rendered?.svg

  return (
    <div
      ref={wrapperRef}
      data-slot="themed-mermaid-block"
      className={cn(
        'memoh-mermaid-block group/mermaid relative my-3.5 overflow-hidden rounded-inset border border-card-border bg-surface [contain:layout_style]',
        className,
      )}
    >
      <div
        className={cn(
          'pointer-events-none absolute top-2 right-2 z-10 flex items-center gap-1 transition-opacity duration-100',
          copied
            ? 'opacity-100'
            : 'opacity-0 group-hover/mermaid:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100',
        )}
      >
        <IconButton
          label={copied ? m.common_copied() : m.common_copy()}
          size="xs"
          className="pointer-events-auto bg-surface/92 group-hover/mermaid:backdrop-blur-xs focus-visible:backdrop-blur-xs"
          onClick={() => {
            void copy(trimmedCode)
          }}
        >
          {copied ? (
            <Check size={13.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
          ) : (
            <Copy size={13.5} strokeWidth={1.65} aria-hidden="true" />
          )}
        </IconButton>
        {activeSvg ? (
          <IconButton
            label={m.v15_desktop_fullscreen()}
            size="xs"
            className="pointer-events-auto bg-surface/92 group-hover/mermaid:backdrop-blur-xs focus-visible:backdrop-blur-xs"
            onClick={() => {
              setZoom(1)
              setFullscreenOpen(true)
            }}
          >
            <Maximize2 size={13} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        ) : null}
      </div>

      {activeSvg && isNearViewport ? (
        <MermaidSvgView
          svg={activeSvg}
          neutral={useNeutralTokens}
          onMeasuredHeight={setPreservedHeight}
          className="flex min-h-[120px] items-center justify-center p-4"
        />
      ) : (
        <ScrollArea orientation="horizontal">
          <pre
            style={preservedHeight ? { minHeight: preservedHeight } : undefined}
            className="memoh-code-pre pr-16 text-ink-3"
          >
            <code>{trimmedCode}</code>
          </pre>
        </ScrollArea>
      )}

      <Dialog open={fullscreenOpen} onOpenChange={setFullscreenOpen}>
        <DialogContent size="3xl" mobilePresentation="center" showClose className="max-w-[min(1080px,calc(100vw-32px))]">
          <DialogHeader className="flex flex-row items-center justify-between gap-3 pr-8">
            <DialogTitle>{m.settings_appearance_mermaidTheme()}</DialogTitle>
            <div className="flex items-center gap-1">
              <IconButton
                label="−"
                size="xs"
                tip={false}
                disabled={zoom <= MIN_ZOOM}
                onClick={() => setZoom((z) => Math.max(MIN_ZOOM, Number((z - ZOOM_STEP).toFixed(2))))}
              >
                <Minus size={13.5} strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
              <span className="min-w-[44px] text-center text-[12px] text-ink-2 tabular-nums">
                {Math.round(zoom * 100)}%
              </span>
              <IconButton
                label="+"
                size="xs"
                tip={false}
                disabled={zoom >= MAX_ZOOM}
                onClick={() => setZoom((z) => Math.min(MAX_ZOOM, Number((z + ZOOM_STEP).toFixed(2))))}
              >
                <Plus size={13.5} strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
              <IconButton
                label={m.settings_keyboard_row_reset()}
                size="xs"
                tip={false}
                disabled={zoom === 1}
                onClick={() => setZoom(1)}
              >
                <RotateCcw size={13} strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
            </div>
          </DialogHeader>
          <ScrollArea
            orientation="both"
            overscroll="contain"
            className="-mx-5 mt-4 min-h-0 flex-1"
            viewportClassName="max-h-[75vh] px-6 py-4"
          >
            <div className="flex min-h-[260px] min-w-full items-center justify-center">
              {fullscreenOpen && fullscreenSvg ? (
                <MermaidSvgView
                  svg={fullscreenSvg}
                  neutral={useNeutralTokens}
                  widthPercent={Math.round(zoom * 100)}
                  className="shrink-0"
                />
              ) : null}
            </div>
          </ScrollArea>
        </DialogContent>
      </Dialog>
    </div>
  )
}
