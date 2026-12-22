import 'katex/dist/katex.min.css'
import { TargetLink } from '@/shared/targets'
import { cjk } from '@streamdown/cjk'
import { createMathPlugin } from '@streamdown/math'
import { Tooltip, cn } from '@memohai/ui'
import { FileText, Globe, Image as ImageIcon } from 'lucide-react'
import { WorkspaceFileMenu } from '@/shared/WorkspaceFileMenu'
import {
  createContext,
  isValidElement,
  memo,
  useContext,
  useMemo,
  useState,
  type ComponentPropsWithoutRef,
  type MouseEvent,
  type ReactNode,
} from 'react'
import { toast } from 'sonner'
import {
  Streamdown,
  defaultRehypePlugins,
  defaultRemarkPlugins,
  useIsCodeFenceIncomplete,
  type StreamdownProps,
} from 'streamdown'
import { useSiteIconQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { InlineImage } from '@/shared/InlineImage'
import { useTheme } from '@/shared/theme'
import { ImageLightboxDialog } from '../dialog/ImageLightboxDialog'
import { ChatCodeBlock } from './ChatCodeBlock'
import { isFenceClose, parseFenceOpen, type OpenFence } from './fence'
import {
  classifyMarkdownLink,
  isBareDomainAutolink,
  parseAssistantTarget,
  resolveMarkdownImageSource,
  type MarkdownLinkTarget,
} from './markdown-links'
import { preprocessMarkdownMath } from './math-preprocess'
import { ThemedMermaidBlock } from './ThemedMermaidBlock'

const MATH_PLUGIN = createMathPlugin({
  singleDollarTextMath: true,
  errorColor: 'var(--ink-3)',
})

// Custom components handle fenced code blocks (viewport-gated Shiki HTML) and Mermaid diagrams
// (wheel-safe SVG + fullscreen modal), so Streamdown only needs CJK and KaTeX plugins.
const STREAMDOWN_PLUGINS = {
  cjk,
  math: MATH_PLUGIN,
}

const STREAMDOWN_CONTROLS = false as const

const LANG_CLASS_RE = /language-([a-zA-Z0-9_+#.-]+)/

export interface MarkdownRenderContextValue {
  readonly allowTargets?: boolean
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenWorkspaceFile?: (path: string) => void
  readonly onOpenBrowserPreview?: (address: string) => void
}

const MarkdownStreamingContext = createContext(false)
const StreamingTailContext = createContext(false)
const MarkdownRenderContext = createContext<MarkdownRenderContextValue>({})

export interface MarkdownRenderContextProviderProps extends MarkdownRenderContextValue {
  readonly children: ReactNode
}

export function MarkdownRenderContextProvider({
  allowTargets,
  botId,
  teamId,
  onOpenWorkspaceFile,
  onOpenBrowserPreview,
  children,
}: MarkdownRenderContextProviderProps) {
  const value = useMemo<MarkdownRenderContextValue>(
    () => ({
      allowTargets,
      botId,
      teamId,
      onOpenWorkspaceFile,
      onOpenBrowserPreview,
    }),
    [allowTargets, botId, teamId, onOpenWorkspaceFile, onOpenBrowserPreview],
  )
  return (
    <MarkdownRenderContext.Provider value={value}>
      {children}
    </MarkdownRenderContext.Provider>
  )
}

function extractPlainText(children: ReactNode): string {
  if (typeof children === 'string') return children
  if (typeof children === 'number') return String(children)
  if (Array.isArray(children)) return children.map(extractPlainText).join('')
  if (isValidElement<{ children?: ReactNode }>(children)) {
    return extractPlainText(children.props.children)
  }
  return ''
}

type MarkdownCodeProps = ComponentPropsWithoutRef<'code'> & {
  readonly 'data-block'?: string
  readonly node?: unknown
}

function MarkdownCode({ className, children, node: _node, ...rest }: MarkdownCodeProps) {
  // Only an actively unclosed code fence at the streaming tail needs streaming mode;
  // already-closed blocks earlier in a streaming reply highlight once via the idle queue and cache.
  const isCodeStreaming = useIsCodeFenceIncomplete()
  const isBlock = 'data-block' in rest

  if (!isBlock) {
    return (
      <code className={cn('memoh-inline-code', className)} {...rest}>
        {children}
      </code>
    )
  }

  const rawCode = extractPlainText(children)
  const match = className ? LANG_CLASS_RE.exec(className) : null
  const language = match?.[1]?.toLowerCase() ?? ''

  if (language === 'mermaid') {
    return <ThemedMermaidBlock code={rawCode} isStreaming={isCodeStreaming} />
  }

  return <ChatCodeBlock code={rawCode} language={language} isStreaming={isCodeStreaming} />
}

type MarkdownStrongProps = ComponentPropsWithoutRef<'strong'> & {
  readonly node?: unknown
}

// Streamdown's default strong renders `<span data-streamdown="strong">`; emit real `<strong>`
// so semantics, accessibility, and `.memoh-markdown strong` typography rules apply cleanly.
function MarkdownStrong({ className, children, node: _node, ...rest }: MarkdownStrongProps) {
  return (
    <strong className={className} {...rest}>
      {children}
    </strong>
  )
}

type MarkdownTableProps = ComponentPropsWithoutRef<'table'> & {
  readonly node?: unknown
}

function MarkdownTable({ className, children, node: _node, ...rest }: MarkdownTableProps) {
  return (
    <div className="memoh-table-frame [contain:layout_style]">
      <div className="scroll-thin overflow-x-auto overflow-y-hidden">
        <table className={className} {...rest}>
          {children}
        </table>
      </div>
    </div>
  )
}

const LINK_TOOLTIP_PROPS = {
  delay: 0,
  side: 'top',
  className: 'max-w-80 rounded-sm whitespace-normal [overflow-wrap:anywhere]',
} as const

function WorkspaceLink({
  onOpen, children, title, filePath, ...props
}: ComponentPropsWithoutRef<'a'> & { onOpen?: () => void; filePath?: string }) {
  const { botId, teamId } = useContext(MarkdownRenderContext)
  const m = useMessages()
  function open(event: MouseEvent<HTMLAnchorElement>) {
    if (event.button > 1) return
    event.preventDefault()
    if (onOpen) onOpen()
    else toast.error(m.chat_workspaceLinkUnavailable())
  }
  const anchor = (
    <a {...props} onClick={open} onAuxClick={open}>
      {children}
    </a>
  )
  const link = title ? <Tooltip {...LINK_TOOLTIP_PROPS} label={title}>{anchor}</Tooltip> : anchor
  if (!filePath) return link
  return (
    <WorkspaceFileMenu path={filePath} botId={botId} teamId={teamId} allowed={Boolean(onOpen)} onOpen={onOpen}>
      <span className="inline-flex max-w-full">{link}</span>
    </WorkspaceFileMenu>
  )
}

type MarkdownImageProps = ComponentPropsWithoutRef<'img'> & {
  readonly node?: HtmlNode
}

// Streamdown preserves its own placeholder scheme through URL sanitization.
// Consume this marker here so it never becomes an image request.
const FAILED_IMAGE_SRC = 'streamdown:memoh-media-error'

function MarkdownImage({
  src,
  alt,
  title,
  className,
  node,
  ...rest
}: MarkdownImageProps) {
  const m = useMessages()
  const { botId, teamId, onOpenWorkspaceFile } = useContext(MarkdownRenderContext)
  const insideLink = node?.data?.insideLink
  const [failedUrl, setFailedUrl] = useState<string | null>(null)
  const [lightboxOpen, setLightboxOpen] = useState(false)

  if (src === FAILED_IMAGE_SRC) {
    return <span role="status">{alt ? `${alt} — ` : ''}{m.errors_media_reference_unavailable()}</span>
  }

  const rawSrc = typeof src === 'string' ? src : ''
  const resolved = resolveMarkdownImageSource(rawSrc, { botId, teamId })
  const label = alt?.trim() || title?.trim() || rawSrc.split('/').pop() || rawSrc

  if (resolved.kind === 'error') {
    return (
      <span
        role="status"
        className="inline-flex items-center gap-1.5 rounded-[var(--radius-sm)] border border-line bg-rail px-2 py-0.5 text-[13px] text-ink-3"
      >
        <ImageIcon size={13} strokeWidth={1.65} aria-hidden="true" />
        <span>
          {label ? `${label} — ` : ''}
          {m.errors_media_reference_unavailable()}
        </span>
      </span>
    )
  }

  const failed = resolved.kind === 'image' && failedUrl === resolved.url
  const path = resolved.workspacePath
  // A linked image belongs to its enclosing anchor, even if it fails to load.
  if (insideLink && (resolved.kind === 'workspace-link' || failed)) {
    return <span>{label}</span>
  }
  if ((resolved.kind === 'workspace-link' || failed) && path && onOpenWorkspaceFile) {
    return (
      <WorkspaceLink
        href={path}
        onOpen={() => onOpenWorkspaceFile(path)}
        className="inline-flex items-center gap-1 align-baseline text-accent"
      >
        <ImageIcon size={14} strokeWidth={1.65} aria-hidden="true" className="shrink-0" />
        <span>{label}</span>
      </WorkspaceLink>
    )
  }

  if (resolved.kind === 'workspace-link') {
    return (
      <span
        role="status"
        className="inline-flex items-center gap-1.5 rounded-[var(--radius-sm)] border border-line bg-rail px-2 py-0.5 text-[13px] text-ink-3"
      >
        <ImageIcon size={13} strokeWidth={1.65} aria-hidden="true" />
        <span>{label}</span>
      </span>
    )
  }

  if (failed) {
    return (
      <span
        role="status"
        className="inline-flex items-center gap-1.5 rounded-[var(--radius-sm)] border border-line bg-rail px-2 py-0.5 text-[13px] text-ink-3"
      >
        <ImageIcon size={13} strokeWidth={1.65} aria-hidden="true" />
        <span>
          {label ? `${label} — ` : ''}
          {m.errors_media_reference_unavailable()}
        </span>
      </span>
    )
  }

  const image = (
    <InlineImage
      {...rest}
      src={resolved.url}
      alt={alt ?? ''}
      title={title}
      maxHeight={360}
      onError={() => setFailedUrl(resolved.url)}
      className={cn('block w-auto max-w-full object-contain', className)}
    />
  )
  if (insideLink) return image

  const downloadName = (resolved.workspacePath ?? rawSrc).split('/').pop()?.split(/[?#]/, 1)[0] || 'image'

  return (
    <>
      <span className="group/md-img relative my-1.5 inline-block max-w-full align-middle">
        <button
          type="button"
          onClick={() => setLightboxOpen(true)}
          aria-label={`${m.common_preview()}: ${label}`}
          className="block max-w-full cursor-zoom-in overflow-hidden rounded-[var(--radius-control)] border border-card-border bg-surface text-left outline-none focus-visible:ring-2 focus-visible:ring-accent"
        >
          {image}
        </button>
      </span>

      <ImageLightboxDialog
        open={lightboxOpen}
        onOpenChange={setLightboxOpen}
        src={resolved.url}
        title={label}
        downloadName={downloadName}
      />
    </>
  )
}

interface LinkNode {
  type: string
  url?: string
  children?: LinkNode[]
}

// Older transcripts contain query-only links, sometimes resolved against
// the workspace root. Preserve only those exact bases before sanitization.
const legacyTargetBases = new Set(['', '/', '/data', '/data/'])

function remarkAssistantReferences() {
  function visit(node: LinkNode) {
    if (node.type === 'image' && node.url?.startsWith('memoh-media-error:')) {
      node.url = FAILED_IMAGE_SRC
    } else if (node.type === 'link' && node.url) {
      const query = node.url.indexOf('?target=')
      if (query >= 0 && legacyTargetBases.has(node.url.slice(0, query))) {
        node.url = '#' + node.url.slice(query + 1)
      }
    }
    node.children?.forEach(visit)
  }
  return visit
}

const assistantRemarkPlugins = [...Object.values(defaultRemarkPlugins), remarkAssistantReferences]

interface HtmlNode {
  tagName?: string
  properties?: Record<string, unknown>
  value?: string
  position?: { start: { offset?: number } }
  data?: { markdownLink?: MarkdownLinkTarget; insideLink?: boolean; trailingAutolink?: boolean }
  children?: HtmlNode[]
}

// Classify once after raw HTML expansion. Keep routing metadata on the HAST
// node so URL sanitization can run normally without losing explicit ports.
function rehypeWorkspaceLinks() {
  function visit(node: HtmlNode, source: string, insideLink = false) {
    if (node.tagName === 'a' && typeof node.properties?.href === 'string') {
      // Markdown encodes brackets in link destinations, including IPv6 hosts.
      const href = node.properties.href.replace(/^(https?:\/\/)?%5B::1%5D:/i, '$1[::1]:')
      const link = classifyMarkdownLink(href)
      if (!link || (link.kind === 'external' && link.href.startsWith('//'))) {
        node.tagName = 'span'
        node.properties = {}
      } else {
        node.data = { ...node.data, markdownLink: link }
        // GFM links partial hosts. Use the visible text because the CJK plugin
        // strips trailing punctuation without adjusting the node's end offset.
        const start = node.position?.start.offset
        const text = node.children?.[0]?.value
        if ((link.kind === 'external' || link.kind === 'browser')
          && start !== undefined && text && source.startsWith(text, start)) {
          // A host or port may continue after "." or ":" even in auto-closed emphasis.
          node.data.trailingAutolink = /^[.:*_~]*$/.test(source.slice(start + text.length))
        }
        if (link.kind === 'browser') node.properties.href = `http://${link.address}`
      }
    } else if (insideLink && node.tagName === 'img') {
      node.data = { ...node.data, insideLink: true }
    }
    for (const child of node.children ?? []) visit(child, source, insideLink || node.tagName === 'a')
  }
  return (tree: HtmlNode, file: { value: unknown }) => visit(tree, String(file.value))
}

const { raw, ...remainingRehypePlugins } = defaultRehypePlugins
const rehypePlugins = [raw, rehypeWorkspaceLinks, ...Object.values(remainingRehypePlugins)]

function LinkGlobe() {
  return <Globe className="pointer-events-none absolute left-0 top-1/2 size-4 -translate-y-1/2" aria-hidden="true" />
}

// Keep the globe visible until the site's image loads. A low-contrast
// monochrome SVG is returned as an inline mask painted in the link color.
function ExternalLinkIcon({ href }: { readonly href: string }) {
  const { resolved } = useTheme()
  const { data } = useSiteIconQuery(href)
  const src = data?.[resolved]
  const mask = resolved === 'dark' ? data?.dark_mask : data?.light_mask
  const [loaded, setLoaded] = useState<string>()
  const [failed, setFailed] = useState<string>()

  if (mask) {
    return (
      <span
        className="pointer-events-none absolute left-0 top-1/2 size-4 -translate-y-1/2 bg-current mask-contain mask-center mask-no-repeat"
        style={{ maskImage: `url(${mask})` }}
        aria-hidden="true"
      />
    )
  }

  const usable = src && failed !== src
  return (
    <>
      {(!usable || loaded !== src) && <LinkGlobe />}
      {usable && (
        <img
          key={src}
          src={src}
          style={{ colorScheme: resolved }}
          alt=""
          aria-hidden="true"
          referrerPolicy="no-referrer"
          loading="lazy"
          className={cn(
            'pointer-events-none absolute left-0 top-1/2 size-4! rounded-none! -translate-y-1/2 object-contain',
            loaded !== src && 'invisible',
          )}
          onLoad={() => setLoaded(src)}
          onError={() => setFailed(src)}
        />
      )}
    </>
  )
}

type MarkdownLinkProps = ComponentPropsWithoutRef<'a'> & {
  readonly node?: HtmlNode
}

function MarkdownLink({
  href: source,
  title,
  children,
  className,
  node,
  target: _target,
  ...rest
}: MarkdownLinkProps) {
  const { allowTargets, onOpenWorkspaceFile, onOpenBrowserPreview } = useContext(MarkdownRenderContext)
  const isStreaming = useContext(MarkdownStreamingContext)
  const pendingAutolink = useContext(StreamingTailContext) && node?.data?.trailingAutolink
  const link = node?.data?.markdownLink
  if (!source || !link || pendingAutolink) return <span className={className}>{children}</span>
  const href = link.kind === 'browser' ? link.href : source
  const label = extractPlainText(children)
  const target = allowTargets && parseAssistantTarget(href)
  if (target) {
    if (isStreaming || !target.key) return <span>{label}</span>
    return (
      <TargetLink source="agent" targetKey={target.key} params={target.handle ? { handle: target.handle } : undefined}>
        {label}
      </TargetLink>
    )
  }

  if (isBareDomainAutolink(label, href)) return <span className={className}>{children}</span>

  if (link.kind === 'file' || link.kind === 'browser') {
    const file = link.kind === 'file'
    const Icon = file ? FileText : Globe
    const destination = file ? link.path : link.address
    const open = file ? onOpenWorkspaceFile : onOpenBrowserPreview
    return (
      <WorkspaceLink
        {...rest}
        href={href}
        title={title || href}
        onOpen={open && (() => open(destination))}
        filePath={file ? destination : undefined}
        className={cn('inline-flex items-baseline gap-1', className)}
      >
        <Icon
          size={13}
          strokeWidth={1.65}
          aria-hidden="true"
          className="inline-block shrink-0 translate-y-[1.5px]"
        />
        <span>{children}</span>
      </WorkspaceLink>
    )
  }

  if (link.kind === 'native') {
    return (
      <a {...rest} href={href} title={title} className={className} onClick={scrollToFootnote}>
        {children}
      </a>
    )
  }

  return (
    <Tooltip {...LINK_TOOLTIP_PROPS} label={title || href}>
      <a
        {...rest}
        href={href}
        target="_blank"
        rel="noopener noreferrer"
        className={cn('relative mx-1 inline-flex max-w-full pl-4.5 align-baseline', className)}
      >
        <ExternalLinkIcon href={href} />
        <span className="min-w-0">{children}</span>
      </a>
    </Tooltip>
  )
}

// Footnote ids repeat across messages. Stay within the originating reply
// and keep the application router's hash unchanged.
function scrollToFootnote(event: MouseEvent<HTMLAnchorElement>) {
  const anchor = event.currentTarget
  if (!anchor.matches('[data-footnote-ref], [data-footnote-backref]')) return
  event.preventDefault()
  const id = anchor.hash.slice(1)
  anchor.closest('.memoh-markdown-chunks')
    ?.querySelector('#' + CSS.escape(id))
    ?.scrollIntoView({ behavior: 'smooth' })
}

const STREAMDOWN_COMPONENTS: NonNullable<StreamdownProps['components']> = {
  a: MarkdownLink as NonNullable<StreamdownProps['components']>['a'],
  code: MarkdownCode as NonNullable<StreamdownProps['components']>['code'],
  img: MarkdownImage as NonNullable<StreamdownProps['components']>['img'],
  strong: MarkdownStrong as NonNullable<StreamdownProps['components']>['strong'],
  table: MarkdownTable as NonNullable<StreamdownProps['components']>['table'],
}

export interface MarkdownBodyProps {
  readonly content: string
  readonly isStreaming?: boolean
  readonly dense?: boolean
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenWorkspaceFile?: (path: string) => void
  readonly onOpenBrowserPreview?: (address: string) => void
  readonly className?: string
}

const MIN_CHUNK_CHARS = 450
const MIN_HEADING_CHUNK_CHARS = 180
const REF_OR_FOOTNOTE_DEF_RE = /^[ \t]{0,3}\[[^\]]+\]:/
const HEADING_LINE_RE = /^#{1,6}[ \t]/
const LIST_ITEM_LINE_RE = /^(?:[-*+][ \t]|\d{1,9}[.)][ \t])/
const INDENTED_LINE_RE = /^(?: {2,}|\t)/

type BlockLineKind = 'heading' | 'fence_close' | 'list' | 'blockquote' | 'table' | 'html' | 'other'

/**
 * Purely splits Markdown into stable top-level chunks along safe blank-line boundaries
 * outside fences, display math, HTML comments, lists, blockquotes, and tables.
 *
 * Splitting eagerly (without a deferred length threshold) ensures every completed prefix
 * chunk keeps an identical string from the moment its following block starts, so
 * `React.memo` freezes prior chunks in place without ever retroactively truncating or
 * remounting chunk 0 mid-stream.
 */
function splitStableMarkdownChunks(source: string): readonly string[] {
  const chunks: string[] = []
  let openFence: OpenFence | null = null
  let inDisplayMath = false
  let inHtmlComment = false
  let prevKind: BlockLineKind = 'other'
  let sawBlank = false
  let chunkStart = 0
  let lastContentEnd = 0
  let pos = 0

  while (pos < source.length) {
    const nl = source.indexOf('\n', pos)
    const lineEnd = nl < 0 ? source.length : nl
    const rawLine = source.slice(pos, lineEnd)
    const line = rawLine.endsWith('\r') ? rawLine.slice(0, -1) : rawLine
    const trimmed = line.trim()

    if (openFence) {
      if (isFenceClose(line, openFence)) {
        openFence = null
        prevKind = 'fence_close'
      }
      sawBlank = false
      lastContentEnd = lineEnd
      pos = nl < 0 ? source.length : nl + 1
      continue
    }

    if (inHtmlComment) {
      if (line.includes('-->')) inHtmlComment = false
      sawBlank = false
      lastContentEnd = lineEnd
      pos = nl < 0 ? source.length : nl + 1
      continue
    }

    if (inDisplayMath) {
      if (trimmed === '$$' || trimmed.includes('\\]')) {
        inDisplayMath = false
      }
      sawBlank = false
      lastContentEnd = lineEnd
      pos = nl < 0 ? source.length : nl + 1
      continue
    }

    if (trimmed.length === 0) {
      sawBlank = true
      pos = nl < 0 ? source.length : nl + 1
      continue
    }

    // Reference link or footnote definitions can resolve across blocks; keep as one chunk.
    if (REF_OR_FOOTNOTE_DEF_RE.test(line)) {
      return [source]
    }

    if (sawBlank && lastContentEnd > chunkStart) {
      const chunkLen = lastContentEnd - chunkStart
      const isIndented = INDENTED_LINE_RE.test(line)
      const continuesPrev =
        isIndented
        || (prevKind === 'list' && LIST_ITEM_LINE_RE.test(line))
        || (prevKind === 'blockquote' && trimmed.startsWith('>'))
        || (prevKind === 'table' && trimmed.startsWith('|'))
        || (prevKind === 'html' && trimmed.startsWith('<'))

      if (
        !continuesPrev
        && (chunkLen >= MIN_CHUNK_CHARS || (HEADING_LINE_RE.test(line) && chunkLen >= MIN_HEADING_CHUNK_CHARS))
      ) {
        chunks.push(source.slice(chunkStart, lastContentEnd))
        chunkStart = pos
      }
    }

    sawBlank = false
    lastContentEnd = lineEnd

    const fence = parseFenceOpen(line)
    if (fence) {
      openFence = fence
      prevKind = 'other'
    } else if (trimmed === '$$' || (trimmed.startsWith('\\[') && !trimmed.includes('\\]'))) {
      inDisplayMath = true
      prevKind = 'other'
    } else if (trimmed.includes('<!--') && !trimmed.includes('-->')) {
      inHtmlComment = true
      prevKind = 'html'
    } else if (HEADING_LINE_RE.test(line)) {
      prevKind = 'heading'
    } else if (LIST_ITEM_LINE_RE.test(line)) {
      prevKind = 'list'
    } else if (trimmed.startsWith('>')) {
      prevKind = 'blockquote'
    } else if (trimmed.startsWith('|')) {
      prevKind = 'table'
    } else if (trimmed.startsWith('<')) {
      prevKind = 'html'
    } else {
      prevKind = 'other'
    }

    pos = nl < 0 ? source.length : nl + 1
  }

  if (chunks.length === 0) return [source]
  if (chunkStart < source.length) {
    chunks.push(source.slice(chunkStart))
  }
  return chunks
}

interface MarkdownChunkProps {
  readonly content: string
  readonly isStreaming: boolean
  readonly allowTargets: boolean
  readonly dense: boolean
  readonly className?: string
}

const MarkdownChunk = memo(function MarkdownChunk({
  content,
  isStreaming,
  allowTargets,
  dense,
  className,
}: MarkdownChunkProps) {
  const normalized = useMemo(() => preprocessMarkdownMath(content), [content])
  // Streamdown renders distinct React subtrees for `mode="streaming"` vs `mode="static"`.
  // Locking the mode at mount keeps settled history fast (`static`) while ensuring chunks
  // born during streaming never unmount/remount Mermaid/code blocks when they freeze or finish.
  const [streamdownMode] = useState<'streaming' | 'static'>(() =>
    isStreaming ? 'streaming' : 'static',
  )
  const markdown = (
    <Streamdown
      className={cn(
        'memoh-markdown select-text',
        dense && 'memoh-markdown-dense',
        className,
      )}
      plugins={STREAMDOWN_PLUGINS}
      rehypePlugins={rehypePlugins}
      remarkPlugins={allowTargets ? assistantRemarkPlugins : undefined}
      components={STREAMDOWN_COMPONENTS}
      controls={STREAMDOWN_CONTROLS}
      mode={streamdownMode}
      isAnimating={isStreaming}
      parseIncompleteMarkdown={isStreaming}
    >
      {normalized}
    </Streamdown>
  )
  // Streamdown trims trailing spaces before the link plugin sees them.
  return (
    <StreamingTailContext.Provider value={isStreaming && !/\s$/.test(content)}>
      {markdown}
    </StreamingTailContext.Provider>
  )
})

/**
 * Shared Memoh 1.0-parity Markdown renderer used by chat transcripts and Markdown file previews.
 * Uses `mode="static"` for settled messages and freezes completed top-level chunks during long
 * streaming responses so per-frame cost stays O(1) and stream completion never remounts prior blocks.
 */
// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const MarkdownBody = memo(function MarkdownBody({
  content,
  isStreaming = false,
  dense = false,
  botId,
  teamId,
  onOpenWorkspaceFile,
  onOpenBrowserPreview,
  className,
}: MarkdownBodyProps) {
  const outerContext = useContext(MarkdownRenderContext)
  const hasContextOverride =
    botId !== undefined
    || teamId !== undefined
    || onOpenWorkspaceFile !== undefined
    || onOpenBrowserPreview !== undefined

  const mergedContext = useMemo<MarkdownRenderContextValue>(
    () => ({
      allowTargets: outerContext.allowTargets,
      botId: botId ?? outerContext.botId,
      teamId: teamId ?? outerContext.teamId,
      onOpenWorkspaceFile: onOpenWorkspaceFile ?? outerContext.onOpenWorkspaceFile,
      onOpenBrowserPreview: onOpenBrowserPreview ?? outerContext.onOpenBrowserPreview,
    }),
    [
      outerContext.allowTargets,
      outerContext.botId,
      outerContext.teamId,
      outerContext.onOpenWorkspaceFile,
      outerContext.onOpenBrowserPreview,
      botId,
      teamId,
      onOpenWorkspaceFile,
      onOpenBrowserPreview,
    ],
  )

  const activeContext = hasContextOverride ? mergedContext : outerContext
  const chunks = useMemo(() => (content ? splitStableMarkdownChunks(content) : null), [content])

  if (!content || !chunks) return null

  const allowTargets = Boolean(activeContext.allowTargets)
  // Always wrap in `.memoh-markdown-chunks` so growing from 1 chunk to N chunks never
  // swaps the root element type or unmounts chunk 0.
  const body = (
    <div className={cn('memoh-markdown-chunks', className)}>
      {chunks.map((chunk, index) => (
        <MarkdownChunk
          key={index}
          content={chunk}
          isStreaming={isStreaming && index === chunks.length - 1}
          allowTargets={allowTargets}
          dense={dense}
        />
      ))}
    </div>
  )

  const wrapped = (
    <MarkdownStreamingContext.Provider value={isStreaming}>
      {body}
    </MarkdownStreamingContext.Provider>
  )

  if (!hasContextOverride) return wrapped

  return (
    <MarkdownRenderContext.Provider value={activeContext}>
      {wrapped}
    </MarkdownRenderContext.Provider>
  )
})
