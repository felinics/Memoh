import { lazy, memo, Suspense } from 'react'
import { Skeleton } from '@memohai/ui'
import { isFenceClose, MarkdownBody, parseFenceOpen, type OpenFence } from '@/shared/markdown'
import { useStreamingText } from './useStreamingText'
import { GenUiErrorBoundary } from '../genui/GenUiErrorBoundary'

const GenUiBlock = lazy(() => import('./GenUiRenderer'))

type MarkdownSegment =
  | { readonly kind: 'markdown'; readonly content: string; readonly start: number }
  | { readonly kind: 'genui'; readonly content: string; readonly unclosed: boolean }

const GENUI_LANG_RE = /^(?:spec|json-render)$/i
const GENUI_FENCE_HINT_RE = /(?:```|~~~)[ \t]*(?:spec|json-render)\b/i

export function splitMarkdownAndGenUi(source: string): MarkdownSegment[] {
  if (!GENUI_FENCE_HINT_RE.test(source)) {
    return [{ kind: 'markdown', content: source, start: 0 }]
  }

  const lines = source.split('\n')
  const segments: MarkdownSegment[] = []
  let markdownLines: string[] = []
  let genuiLines: string[] | null = null
  let activeFence: OpenFence | null = null
  let markdownStart = 0
  let nextLineStart = 0

  for (const line of lines) {
    nextLineStart += line.length + 1
    if (genuiLines !== null && activeFence) {
      if (isFenceClose(line, activeFence)) {
        segments.push({
          kind: 'genui',
          content: genuiLines.join('\n'),
          unclosed: false,
        })
        genuiLines = null
        activeFence = null
        markdownStart = nextLineStart
      } else {
        genuiLines.push(line)
      }
      continue
    }

    if (activeFence) {
      markdownLines.push(line)
      if (isFenceClose(line, activeFence)) {
        activeFence = null
      }
      continue
    }

    const fence = parseFenceOpen(line)
    if (fence && GENUI_LANG_RE.test(fence.info)) {
      if (markdownLines.length > 0) {
        const text = markdownLines.join('\n')
        if (text.trim()) {
          segments.push({ kind: 'markdown', content: text, start: markdownStart })
        }
        markdownLines = []
      }
      genuiLines = []
      activeFence = fence
      continue
    }

    if (fence) {
      activeFence = fence
    }
    markdownLines.push(line)
  }

  if (genuiLines !== null) {
    segments.push({
      kind: 'genui',
      content: genuiLines.join('\n'),
      unclosed: true,
    })
  } else if (markdownLines.length > 0) {
    const text = markdownLines.join('\n')
    if (text.length > 0) {
      segments.push({ kind: 'markdown', content: text, start: markdownStart })
    }
  }

  return segments
}

export interface MarkdownContentProps {
  readonly content: string
  readonly genUiKey?: string
  readonly isStreaming?: boolean
  readonly dense?: boolean
  readonly onSendPrompt?: (prompt: string) => void
  readonly className?: string
}

function ChatMarkdown({
  content,
  isStreaming = false,
  dense,
  className,
}: Pick<MarkdownContentProps, 'content' | 'isStreaming' | 'dense' | 'className'>) {
  const visible = useStreamingText(content, isStreaming)
  return <MarkdownBody content={visible} isStreaming={isStreaming} dense={dense} className={className} />
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const MarkdownContent = memo(function MarkdownContent({
  content,
  genUiKey,
  isStreaming = false,
  dense = false,
  onSendPrompt,
  className,
}: MarkdownContentProps) {
  if (!content) return null
  const segments = splitMarkdownAndGenUi(content)

  if (segments.length === 1 && segments[0]?.kind === 'markdown') {
    return (
      <ChatMarkdown
        content={segments[0].content}
        isStreaming={isStreaming}
        dense={dense}
        className={className}
      />
    )
  }

  const lastIndex = segments.length - 1
  return (
    <div className="space-y-2.5">
      {segments.map((segment, index) => {
        const segmentStreaming = isStreaming && index === lastIndex
        if (segment.kind === 'genui') {
          const streaming = segmentStreaming && segment.unclosed
          const cardKey = genUiKey ? `${genUiKey}:${index}` : undefined
          return (
            <GenUiErrorBoundary key={cardKey ?? `genui-${index}`} rawSource={segment.content} isStreaming={streaming}>
              <Suspense fallback={<Skeleton className="my-3 h-12 w-full rounded-xl" />}>
                <GenUiBlock
                  rawSource={segment.content}
                  cardKey={cardKey}
                  isStreaming={streaming}
                  onSendPrompt={isStreaming ? undefined : onSendPrompt}
                />
              </Suspense>
            </GenUiErrorBoundary>
          )
        }
        return (
          <ChatMarkdown
            key={`md-${index}`}
            content={segment.content}
            isStreaming={segmentStreaming}
            dense={dense}
            className={className}
          />
        )
      })}
    </div>
  )
})
