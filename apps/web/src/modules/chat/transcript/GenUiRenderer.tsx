// React adapter for Cloud 31758ab9, components/generative-ui/chat-generative-ui-block.vue.
import { JSONUIProvider, Renderer } from '@json-render/react'
import { Collapse, Skeleton, copyTextToClipboard } from '@memohai/ui'
import { useContext, useLayoutEffect, useState, useSyncExternalStore } from 'react'
import { toast } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { GenUiFallback } from '../genui/GenUiErrorBoundary'
import { GenUiHistory, PanelState } from '../genui/view-state'
import { PromptReady, createGenerativeUiRegistry } from '../genui/registry'
import { IncrementalSpecCompiler, createSafeStateStore, generativeUiDirectives } from '../genui/spec-stream'

interface GenUiBlockProps {
  readonly cardKey?: string
  readonly rawSource: string
  readonly isStreaming: boolean
  readonly onSendPrompt?: (prompt: string) => void
}

// Each fence owns its compiler and store. Apply incoming patches outside render:
// a state patch can synchronously notify controls that are already mounted.
function createBlock(initial: GenUiBlockProps, messages: ReturnType<typeof useMessages>, edits?: Record<string, unknown>) {
  const store = createSafeStateStore()
  const compiler = new IncrementalSpecCompiler(store)
  let current = initial
  let m = messages
  let snapshot = compiler.update(initial.rawSource, initial.isStreaming)
  if (edits) store.update(edits)
  const listeners = new Set<() => void>()
  const { registry, handlers } = createGenerativeUiRegistry({
    sendPrompt(prompt) {
      if (!current.isStreaming) current.onSendPrompt?.(prompt)
    },
    async copyText(text) {
      if (await copyTextToClipboard(text)) toast.success(m.common_copied())
      else toast.error(m.common_copyFailed())
    },
  })
  return {
    registry,
    store,
    handlers: handlers(() => undefined, store.getSnapshot),
    getSnapshot: () => snapshot,
    subscribe(listener: () => void) {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    sync(props: GenUiBlockProps, messages: ReturnType<typeof useMessages>) {
      const previous = current
      current = props
      m = messages
      if (previous.rawSource === props.rawSource && previous.isStreaming === props.isStreaming) return
      const next = compiler.update(props.rawSource, props.isStreaming)
      if (next === snapshot) return
      snapshot = next
      for (const listener of listeners) listener()
    },
  }
}

export default function GenUiBlock(props: GenUiBlockProps) {
  const m = useMessages()
  const history = useContext(GenUiHistory)
  const { cardKey } = props
  const [saved] = useState(() => cardKey ? history?.get(cardKey) : undefined)
  const [panels] = useState(() => saved?.panels ?? new Map<string, string | string[]>())
  const [block] = useState(() => createBlock(props, m, saved?.edits))
  useLayoutEffect(() => {
    if (!history || !cardKey) return
    return () => {
      const { store } = block
      if (!store.dirtyPaths.size && !panels.size) return
      const edits = Object.fromEntries(Array.from(store.dirtyPaths, path => [path, store.get(path)]))
      history.set(cardKey, { edits, panels })
    }
  }, [block, cardKey, history, panels])
  const { spec, hasRenderableRoot } = useSyncExternalStore(block.subscribe, block.getSnapshot)
  useLayoutEffect(() => block.sync(props, m), [block, props, m])

  const { rawSource, isStreaming, onSendPrompt } = props
  if (!hasRenderableRoot && !isStreaming) return <GenUiFallback rawSource={rawSource} />
  return (
    <div data-generative-ui="" data-streaming={isStreaming || undefined} className="relative not-prose my-3 w-full">
      <Collapse open={isStreaming} unmountOnClose>
        <div data-generative-ui-status="" role="status" aria-live="polite" className="pb-2 text-[14px] text-cop-title select-none">
          <span className="tool-shimmer-text">{m.chat_process_generatingUi()}</span>
        </div>
      </Collapse>
      <div className="-mx-0.5 px-0.5 py-0.5">
        {hasRenderableRoot && spec ? (
          <PromptReady value={Boolean(onSendPrompt) && !isStreaming}>
            <JSONUIProvider
              registry={block.registry}
              store={block.store}
              handlers={block.handlers}
              directives={generativeUiDirectives}
            >
              <PanelState value={panels}>
                <Renderer spec={spec} registry={block.registry} loading={isStreaming} />
              </PanelState>
            </JSONUIProvider>
          </PromptReady>
        ) : (
          <div data-generative-ui-skeleton="" className="space-y-2.5 py-1">
            <Skeleton className="h-3.5 w-28 rounded-sm" />
            <Skeleton className="h-7 w-44 rounded-md" />
            <Skeleton className="h-12 w-full rounded-xl" />
          </div>
        )}
      </div>
    </div>
  )
}
