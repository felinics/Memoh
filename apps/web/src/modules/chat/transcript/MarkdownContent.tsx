import { memo } from 'react'
import { MarkdownBody } from '@/shared/markdown'
import { useStreamingText } from './useStreamingText'

export interface MarkdownContentProps {
  readonly content: string
  readonly isStreaming?: boolean
  readonly dense?: boolean
  readonly className?: string
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const MarkdownContent = memo(function MarkdownContent({
  content,
  isStreaming = false,
  dense = false,
  className,
}: MarkdownContentProps) {
  const visible = useStreamingText(content, isStreaming)
  if (!content) return null
  return <MarkdownBody content={visible} isStreaming={isStreaming} dense={dense} className={className} />
})
