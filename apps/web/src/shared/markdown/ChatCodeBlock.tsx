import { code as shikiPlugin, type HighlightResult, type ThemeInput } from '@streamdown/code'
import { cn, useCopyFeedback } from '@memohai/ui'
import { Check, Copy } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useUserPreferences } from '@/data'
import { useMessages } from '@/infra/i18n'
import { createLruCache } from './lru-cache'
import { useNearViewport } from './viewport-observer'

const SAFE_CSS_VALUE_RE = /^[a-zA-Z0-9#(),.%_\s-]+$/
const STYLE_KEYS_IN_ORDER = [
  ['color', '--shiki-light'],
  ['--shiki-dark', '--shiki-dark'],
  ['font-style', '--shiki-light-font-style'],
  ['--shiki-dark-font-style', '--shiki-dark-font-style'],
  ['font-weight', '--shiki-light-font-weight'],
  ['--shiki-dark-font-weight', '--shiki-dark-font-weight'],
  ['text-decoration', '--shiki-light-text-decoration'],
  ['--shiki-dark-text-decoration', '--shiki-dark-text-decoration'],
] as const

const highlightedHtmlCache = createLruCache<string>(220)

const STREAMING_THROTTLE_MS = 180
const SETTLED_VIEWPORT_DEBOUNCE_MS = 120
const IDLE_HIGHLIGHT_TIMEOUT_MS = 1000
const FALLBACK_SLICE_DELAY_MS = 32
const MAX_HIGHLIGHT_CHARS = 100_000

type ScheduledDrain =
  | { readonly kind: 'idle'; readonly id: number }
  | { readonly kind: 'timeout'; readonly id: ReturnType<typeof setTimeout> }

const highlightQueue = new Set<() => void>()
let scheduledDrain: ScheduledDrain | null = null

function clearScheduledDrain(): void {
  if (!scheduledDrain) return
  const handle = scheduledDrain
  scheduledDrain = null
  if (handle.kind === 'idle' && typeof window !== 'undefined' && typeof window.cancelIdleCallback === 'function') {
    window.cancelIdleCallback(handle.id)
  } else if (handle.kind === 'timeout') {
    clearTimeout(handle.id)
  }
}

function scheduleNextDrain(): void {
  if (scheduledDrain || highlightQueue.size === 0) return
  if (typeof window !== 'undefined' && typeof window.requestIdleCallback === 'function') {
    const id = window.requestIdleCallback(drainOneHighlight, { timeout: IDLE_HIGHLIGHT_TIMEOUT_MS })
    scheduledDrain = { kind: 'idle', id }
    return
  }
  const id = setTimeout(drainOneHighlight, FALLBACK_SLICE_DELAY_MS)
  scheduledDrain = { kind: 'timeout', id }
}

function drainOneHighlight(): void {
  scheduledDrain = null
  const nextJob = highlightQueue.values().next().value
  if (!nextJob) return
  highlightQueue.delete(nextJob)
  try {
    nextJob()
  } finally {
    scheduleNextDrain()
  }
}

function enqueueHighlight(job: () => void): () => void {
  highlightQueue.add(job)
  scheduleNextDrain()
  return () => {
    highlightQueue.delete(job)
    if (highlightQueue.size === 0) {
      clearScheduledDrain()
    }
  }
}

function escapeHtml(text: string): string {
  return text
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll('\'', '&#39;')
}

interface ResolvedTokenStyle {
  readonly styleAttr: string
  readonly hasDecoration: boolean
}

function resolveTokenStyle(token: HighlightResult['tokens'][number][number]): ResolvedTokenStyle {
  if (token.content.trim().length === 0) {
    return { styleAttr: '', hasDecoration: false }
  }
  const styleParts: string[] = []
  let hasDecoration = false
  const htmlStyle = token.htmlStyle
  if (htmlStyle && typeof htmlStyle === 'object') {
    for (const [rawKey, cssVar] of STYLE_KEYS_IN_ORDER) {
      const value = htmlStyle[rawKey]
      if (typeof value === 'string' && SAFE_CSS_VALUE_RE.test(value)) {
        styleParts.push(`${cssVar}:${value}`)
        if (rawKey === 'text-decoration' || rawKey === '--shiki-dark-text-decoration') {
          hasDecoration = true
        }
      }
    }
  } else if (token.color && SAFE_CSS_VALUE_RE.test(token.color)) {
    styleParts.push(`--shiki-light:${token.color};--shiki-dark:${token.color}`)
  }
  return {
    styleAttr: styleParts.join(';'),
    hasDecoration,
  }
}

function serializeTokensToHtml(result: HighlightResult): string {
  const lineHtmls: string[] = []
  for (const line of result.tokens) {
    let lineOut = ''
    let activeStyle = ''
    let activeHasDecoration = false
    let buffered = ''
    let pendingSpace = ''

    const flushActive = () => {
      if (buffered) {
        if (activeStyle) {
          lineOut += `<span class="shiki-tok" style="${activeStyle}">${buffered}</span>`
        } else {
          lineOut += buffered
        }
        buffered = ''
      }
      if (pendingSpace) {
        lineOut += pendingSpace
        pendingSpace = ''
      }
      activeStyle = ''
      activeHasDecoration = false
    }

    for (const token of line) {
      const escaped = escapeHtml(token.content)
      if (!escaped) continue

      const { styleAttr, hasDecoration } = resolveTokenStyle(token)
      const isWhitespaceOnly = token.content.trim().length === 0

      if (isWhitespaceOnly) {
        if (activeStyle && !activeHasDecoration) {
          pendingSpace += escaped
        } else {
          flushActive()
          lineOut += escaped
        }
        continue
      }

      if (styleAttr === activeStyle) {
        if (pendingSpace) {
          buffered += pendingSpace
          pendingSpace = ''
        }
        buffered += escaped
      } else {
        flushActive()
        activeStyle = styleAttr
        activeHasDecoration = hasDecoration
        buffered = escaped
      }
    }

    flushActive()
    lineHtmls.push(lineOut)
  }
  return lineHtmls.join('\n')
}

function trimTrailingNewline(raw: string): string {
  let end = raw.length
  while (end > 0 && raw[end - 1] === '\n') {
    end -= 1
  }
  return raw.slice(0, end)
}

/** `gap` marks a jump between two separate parts of the same file. */
export type CodeLineKind = 'context' | 'add' | 'remove' | 'gap'

export interface ChatCodeBlockProps {
  readonly code: string
  readonly language?: string
  readonly isStreaming?: boolean
  /** Shows the code as a terminal command followed by this output. */
  readonly output?: string
  /** Shows the code as a diff. Each entry describes the line at the same index. */
  readonly lineKinds?: readonly CodeLineKind[]
  readonly className?: string
}

/**
 * Memoh 1.0-parity frameless code block:
 * - Rounded code surface with subtle hover Copy button (no language bar / line numbers)
 * - Viewport-gated Shiki HTML highlighting via shared IntersectionObserver (off-screen blocks
 *   drop to a 2-node `<pre><code>` with 0px height shift)
 * - Never pollutes LRU cache with intermediate streaming prefixes and holds the latest
 *   highlighted frame while streaming to prevent 1-frame unstyled flicker
 */
export function ChatCodeBlock({
  code,
  language = '',
  isStreaming = false,
  output,
  lineKinds,
  className,
}: ChatCodeBlockProps) {
  const m = useMessages()
  const { shikiThemeLight, shikiThemeDark } = useUserPreferences()
  const { copied, copy } = useCopyFeedback(1500)
  const containerRef = useRef<HTMLDivElement>(null)
  const lastStreamHighlightAtRef = useRef(0)
  const isNearViewport = useNearViewport(containerRef, isStreaming)
  const [rendered, setRendered] = useState<{
    readonly key: string
    readonly code: string
    readonly lang: string
    readonly themesKey: string
    readonly html: string
  } | null>(null)

  const isTerminal = output !== undefined
  const trimmedCode = trimTrailingNewline(code)
  const copyText = (lineKinds
    ? code.split('\n').filter((_, index) => lineKinds[index] === 'context' || lineKinds[index] === 'add').join('\n')
    : trimmedCode) || output || ''
  const normalizedLang = language.trim().toLowerCase() || 'text'
  const themesKey = `${shikiThemeLight}\0${shikiThemeDark}`
  const cacheKey = `${normalizedLang}\0${themesKey}\0${trimmedCode}`
  const isPlainText =
    !trimmedCode
    || normalizedLang === 'text'
    || normalizedLang === 'plaintext'
    || trimmedCode.length > MAX_HIGHLIGHT_CHARS

  const exactHtml = isNearViewport && !isPlainText
    ? (rendered?.key === cacheKey ? rendered.html : highlightedHtmlCache.peek(cacheKey))
    : undefined

  // While streaming, keep the highlighted prefix of the same block and append any newly
  // arrived characters as plain text so updates stay 60fps without unstyled flicker.
  const canExtendRendered =
    exactHtml === undefined
    && isNearViewport
    && isStreaming
    && !isPlainText
    && rendered !== null
    && rendered.lang === normalizedLang
    && rendered.themesKey === themesKey
    && trimmedCode.startsWith(rendered.code)

  const displayHtml = exactHtml ?? (canExtendRendered ? rendered.html : undefined)
  const diffLines = lineKinds ? (displayHtml ?? escapeHtml(trimmedCode)).split('\n') : []
  const trailingPlainText = canExtendRendered ? trimmedCode.slice(rendered.code.length) : ''

  useEffect(() => {
    if (!isNearViewport || isPlainText) return
    if (highlightedHtmlCache.peek(cacheKey) !== undefined) return

    let cancelled = false
    const commit = (result: HighlightResult) => {
      if (cancelled) return
      const html = serializeTokensToHtml(result)
      if (!isStreaming) {
        highlightedHtmlCache.set(cacheKey, html)
      }
      setRendered({ key: cacheKey, code: trimmedCode, lang: normalizedLang, themesKey, html })
    }

    const runHighlight = () => {
      if (cancelled) return
      const syncResult = shikiPlugin.highlight(
        {
          code: trimmedCode,
          language: normalizedLang as Parameters<typeof shikiPlugin.highlight>[0]['language'],
          themes: [shikiThemeLight as ThemeInput, shikiThemeDark as ThemeInput],
          isIncomplete: isStreaming,
        },
        commit,
      )
      if (syncResult) {
        commit(syncResult)
      }
    }

    if (isStreaming) {
      const elapsed = Date.now() - lastStreamHighlightAtRef.current
      const delay = Math.max(0, STREAMING_THROTTLE_MS - elapsed)
      const timerId = setTimeout(() => {
        if (cancelled) return
        lastStreamHighlightAtRef.current = Date.now()
        runHighlight()
      }, delay)
      return () => {
        cancelled = true
        clearTimeout(timerId)
      }
    }

    // Wait briefly before enqueuing settled blocks so fast-scrolling blocks never trigger
    // Shiki, then process queued highlights cooperatively one per idle slice.
    let cancelQueued: (() => void) | null = null
    const debounceId = setTimeout(() => {
      if (cancelled) return
      cancelQueued = enqueueHighlight(runHighlight)
    }, SETTLED_VIEWPORT_DEBOUNCE_MS)

    return () => {
      cancelled = true
      clearTimeout(debounceId)
      cancelQueued?.()
    }
  }, [cacheKey, isNearViewport, isPlainText, isStreaming, normalizedLang, shikiThemeDark, shikiThemeLight, themesKey, trimmedCode])

  return (
    <div
      ref={containerRef}
      data-slot="chat-code-block"
      className={cn(
        'memoh-code-block group/code relative my-3.5 overflow-hidden rounded-inset border border-inset-border bg-code [contain:layout_style]',
        className,
      )}
    >
      <div
        className={cn(
          'pointer-events-none absolute top-2 right-2 z-10 transition-opacity duration-100',
          copied
            ? 'opacity-100'
            : 'opacity-0 group-hover/code:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100',
        )}
      >
        <button
          type="button"
          aria-label={copied ? m.common_copied() : m.common_copy()}
          title={copied ? m.common_copied() : m.common_copy()}
          className="pointer-events-auto grid size-6 shrink-0 place-items-center rounded-md bg-code/92 text-ink-3 outline-none select-none hover:bg-hover-layer hover:text-ink focus-visible:bg-hover-layer focus-visible:text-ink group-hover/code:backdrop-blur-xs focus-visible:backdrop-blur-xs"
          onClick={() => {
            void copy(copyText)
          }}
        >
          {copied ? (
            <Check size={13.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
          ) : (
            <Copy size={13.5} strokeWidth={1.65} aria-hidden="true" />
          )}
        </button>
      </div>

      <div className={cn('scroll-thin', isTerminal ? 'terminal-scroll max-h-72 overflow-y-auto' : 'overflow-x-auto overflow-y-hidden')}>
        <pre className={cn('memoh-code-pre pr-11', isTerminal && 'is-terminal', lineKinds && 'is-diff')}>
          {isTerminal && !lineKinds && trimmedCode && <span className="text-ink-3 select-none">$ </span>}
          {lineKinds ? (
            <code>
              {trimmedCode && lineKinds.map((kind, index) => (
                <span
                  key={index}
                  className="memoh-diff-line"
                  data-kind={kind}
                  dangerouslySetInnerHTML={{ __html: diffLines[index] ?? '' }}
                />
              ))}
            </code>
          ) : displayHtml !== undefined ? (
            trailingPlainText ? (
              <code>
                <span dangerouslySetInnerHTML={{ __html: displayHtml }} />
                {trailingPlainText}
              </code>
            ) : (
              <code dangerouslySetInnerHTML={{ __html: displayHtml }} />
            )
          ) : (
            <code>{trimmedCode}</code>
          )}
          {output && (
            <span className={cn('text-cop-title', lineKinds && 'memoh-diff-output')}>
              {trimmedCode && !lineKinds && '\n'}{output}
            </span>
          )}
        </pre>
      </div>
    </div>
  )
}
