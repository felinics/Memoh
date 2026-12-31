import { prefersReducedMotion } from '@memohai/ui'
import { createSmoothMarkdownStream, RENDERER_STREAM_DEFAULTS } from 'markstream-core'
import { useLayoutEffect, useRef, useState } from 'react'

export function useStreamingText(content: string, isStreaming: boolean) {
  const [visible, setVisible] = useState(content)
  const active = useRef<ReturnType<typeof createSmoothMarkdownStream> | null>(null)
  const catchUp = useRef(false)
  const smooth = isStreaming && !prefersReducedMotion()

  useLayoutEffect(() => {
    if (!smooth) return
    const stream = createSmoothMarkdownStream({
      ...RENDERER_STREAM_DEFAULTS,
      // Replies arrive in batches. Keep the queue short even at high token rates.
      targetLatencyMs: 120,
      catchUpLatencyMs: 60,
      catchUpThreshold: 32,
      burstInitialContent: true,
      burstRevealThresholdChars: 256,
    })
    active.current = stream
    stream.subscribe(() => setVisible(stream.getSnapshot().visible))

    // The runtime coalesces updates while hidden. Its first frame back may
    // contain a whole reply, so accept the next projection as a new baseline.
    function onVisibilityChange() {
      if (document.hidden) return
      catchUp.current = true
      stream.flush()
    }
    document.addEventListener('visibilitychange', onVisibilityChange)
    return () => {
      document.removeEventListener('visibilitychange', onVisibilityChange)
      stream.destroy()
      active.current = null
    }
  }, [smooth])

  useLayoutEffect(() => {
    const stream = active.current
    if (!stream) return
    const { source } = stream.getSnapshot()
    if (catchUp.current || !source || !content.startsWith(source)) {
      catchUp.current = false
      stream.reset(content)
    } else {
      stream.enqueue(content.slice(source.length))
    }
  }, [content, smooth])

  if (!smooth) return content

  // A partial emphasis opener after a list marker ("- *") parses as a
  // nested list. Reveal the marker with its text to avoid a transient bullet.
  const lineStart = visible.lastIndexOf('\n') + 1
  const tail = visible.slice(lineStart)
  return /^ {0,3}(?:[-+*]|\d{1,9}[.)])[ \t]*[*_]{0,2}$/.test(tail)
    ? visible.slice(0, lineStart)
    : visible
}
