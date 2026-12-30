import { useEffect, useId, useRef, useState } from 'react'
import type * as Monaco from 'monaco-editor'
import { basenameOfPath } from '@memohai/core/sidebar'
import { ScrollArea, cn } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { useTheme } from '@/shared/theme'
import {
  inferMonacoLanguage,
  loadMonaco,
  readMonacoFontFamily,
  syncMemohMonacoThemes,
} from './monaco-lazy'

export interface MonacoDiffViewerProps {
  readonly originalValue: string
  readonly modifiedValue: string
  readonly path: string
  readonly className?: string
}

const SIDE_BY_SIDE_MIN_WIDTH = 520

function buildDiffModelUri(
  monaco: typeof Monaco,
  instanceId: string,
  side: 'original' | 'modified',
  filePath: string,
): Monaco.Uri {
  const filename = basenameOfPath(filePath) || 'file.txt'
  const safeName = filename.replace(/[^a-zA-Z0-9._-]/g, '_')
  return monaco.Uri.from({
    scheme: 'memoh-diff',
    path: `/${instanceId}/${side}/${safeName}`,
  })
}

function createDiffModel(
  monaco: typeof Monaco,
  instanceId: string,
  side: 'original' | 'modified',
  filePath: string,
  value: string,
): Monaco.editor.ITextModel {
  const uri = buildDiffModelUri(monaco, instanceId, side, filePath)
  const existing = monaco.editor.getModel(uri)
  if (existing && !existing.isDisposed()) {
    existing.dispose()
  }
  return monaco.editor.createModel(value, inferMonacoLanguage(filePath), uri)
}

function buildDiffEditorOptions(
  renderSideBySide: boolean,
): Monaco.editor.IStandaloneDiffEditorConstructionOptions {
  return {
    readOnly: true,
    originalEditable: false,
    automaticLayout: true,
    renderSideBySide,
    useInlineViewWhenSpaceIsLimited: false,
    minimap: { enabled: false },
    scrollBeyondLastLine: false,
    fontSize: 12.5,
    lineHeight: 21,
    fontFamily: readMonacoFontFamily(),
    overviewRulerBorder: false,
    glyphMargin: false,
    renderIndicators: true,
    ignoreTrimWhitespace: false,
    padding: { top: 10, bottom: 16 },
    scrollbar: {
      vertical: 'auto',
      horizontal: 'auto',
      verticalScrollbarSize: 8,
      horizontalScrollbarSize: 8,
      useShadows: false,
    },
  }
}

export function MonacoDiffViewer({
  originalValue,
  modifiedValue,
  path,
  className,
}: MonacoDiffViewerProps) {
  const m = useMessages()
  const { isDark } = useTheme()
  const rawId = useId()
  const instanceId = rawId.replace(/[^a-zA-Z0-9_-]/g, '_')

  const containerRef = useRef<HTMLDivElement | null>(null)
  const monacoRef = useRef<typeof Monaco | null>(null)
  const diffEditorRef = useRef<Monaco.editor.IStandaloneDiffEditor | null>(null)
  const originalModelRef = useRef<Monaco.editor.ITextModel | null>(null)
  const modifiedModelRef = useRef<Monaco.editor.ITextModel | null>(null)
  const modelPathRef = useRef(path)
  const sideBySideRef = useRef(false)
  const initialSnapshotRef = useRef({ originalValue, modifiedValue, path })

  const [status, setStatus] = useState<'loading' | 'ready' | 'error'>('loading')

  useEffect(() => {
    const container = containerRef.current
    if (!container) return

    let disposed = false

    void loadMonaco()
      .then((monaco) => {
        if (disposed || !containerRef.current) return

        const initial = initialSnapshotRef.current
        const originalModel = createDiffModel(
          monaco,
          instanceId,
          'original',
          initial.path,
          initial.originalValue,
        )
        const modifiedModel = createDiffModel(
          monaco,
          instanceId,
          'modified',
          initial.path,
          initial.modifiedValue,
        )

        syncMemohMonacoThemes(monaco)
        const initialSideBySide = containerRef.current.clientWidth >= SIDE_BY_SIDE_MIN_WIDTH
        sideBySideRef.current = initialSideBySide

        const diffEditor = monaco.editor.createDiffEditor(
          containerRef.current,
          buildDiffEditorOptions(initialSideBySide),
        )
        diffEditor.setModel({
          original: originalModel,
          modified: modifiedModel,
        })

        monacoRef.current = monaco
        diffEditorRef.current = diffEditor
        originalModelRef.current = originalModel
        modifiedModelRef.current = modifiedModel
        modelPathRef.current = initial.path
        setStatus('ready')
      })
      .catch(() => {
        if (!disposed) {
          setStatus('error')
        }
      })

    return () => {
      disposed = true
      const editor = diffEditorRef.current
      diffEditorRef.current = null
      if (editor) {
        editor.setModel(null)
        editor.dispose()
      }
      if (originalModelRef.current && !originalModelRef.current.isDisposed()) {
        originalModelRef.current.dispose()
      }
      originalModelRef.current = null
      if (modifiedModelRef.current && !modifiedModelRef.current.isDisposed()) {
        modifiedModelRef.current.dispose()
      }
      modifiedModelRef.current = null
      monacoRef.current = null
    }
  }, [instanceId])

  useEffect(() => {
    const monaco = monacoRef.current
    const diffEditor = diffEditorRef.current
    const currentOriginal = originalModelRef.current
    const currentModified = modifiedModelRef.current
    if (status !== 'ready' || !monaco || !diffEditor || !currentOriginal || !currentModified) {
      return
    }

    if (modelPathRef.current !== path) {
      const nextOriginal = createDiffModel(monaco, instanceId, 'original', path, originalValue)
      const nextModified = createDiffModel(monaco, instanceId, 'modified', path, modifiedValue)
      diffEditor.setModel({
        original: nextOriginal,
        modified: nextModified,
      })
      if (!currentOriginal.isDisposed()) currentOriginal.dispose()
      if (!currentModified.isDisposed()) currentModified.dispose()
      originalModelRef.current = nextOriginal
      modifiedModelRef.current = nextModified
      modelPathRef.current = path
      return
    }

    if (currentOriginal.getValue() !== originalValue) {
      currentOriginal.setValue(originalValue)
    }
    if (currentModified.getValue() !== modifiedValue) {
      currentModified.setValue(modifiedValue)
    }
  }, [instanceId, modifiedValue, originalValue, path, status])

  useEffect(() => {
    const container = containerRef.current
    const diffEditor = diffEditorRef.current
    if (status !== 'ready' || !container || !diffEditor) return

    const syncLayoutMode = (width: number) => {
      const nextSideBySide = width >= SIDE_BY_SIDE_MIN_WIDTH
      if (sideBySideRef.current === nextSideBySide) return
      sideBySideRef.current = nextSideBySide
      diffEditor.updateOptions({ renderSideBySide: nextSideBySide })
    }

    syncLayoutMode(container.clientWidth)

    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver((entries) => {
      const width = entries[0]?.contentRect.width ?? container.clientWidth
      syncLayoutMode(width)
    })
    observer.observe(container)
    return () => {
      observer.disconnect()
    }
  }, [status])

  useEffect(() => {
    const monaco = monacoRef.current
    const diffEditor = diffEditorRef.current
    if (status !== 'ready' || !monaco || !diffEditor) return

    void isDark
    syncMemohMonacoThemes(monaco)
    diffEditor.updateOptions({ fontFamily: readMonacoFontFamily() })

    if (typeof document === 'undefined' || typeof MutationObserver === 'undefined') {
      return
    }
    const observer = new MutationObserver(() => {
      syncMemohMonacoThemes(monaco)
      diffEditor.updateOptions({ fontFamily: readMonacoFontFamily() })
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['class', 'style', 'data-theme', 'data-color-scheme'],
    })
    return () => {
      observer.disconnect()
    }
  }, [isDark, status])

  if (status === 'error') {
    return (
      <div className={cn('grid min-h-0 flex-1 grid-cols-1 divide-y divide-line bg-page sm:grid-cols-2 sm:divide-x sm:divide-y-0', className)}>
        <div className="flex min-h-0 flex-col">
          <div className="border-b border-line bg-surface px-3 py-1.5 text-[11.5px] font-medium text-ink-2">
            {m.bots_files_compare_disk()}
          </div>
          <ScrollArea orientation="both" className="min-h-0 flex-1" viewportClassName="h-full">
            <pre className="m-0 px-3 py-2 font-mono text-[12px] leading-[20px] whitespace-pre text-ink-2 select-text">
              {originalValue}
            </pre>
          </ScrollArea>
        </div>
        <div className="flex min-h-0 flex-col">
          <div className="border-b border-line bg-surface px-3 py-1.5 text-[11.5px] font-medium text-ink-2">
            {m.bots_files_compare_yours()}
          </div>
          <ScrollArea orientation="both" className="min-h-0 flex-1" viewportClassName="h-full">
            <pre className="m-0 px-3 py-2 font-mono text-[12px] leading-[20px] whitespace-pre text-ink-2 select-text">
              {modifiedValue}
            </pre>
          </ScrollArea>
        </div>
      </div>
    )
  }

  return (
    <div
      className={cn('relative h-full min-h-0 w-full flex-1 overflow-hidden bg-page', className)}
    >
      <div
        ref={containerRef}
        className={cn('h-full w-full', status !== 'ready' && 'opacity-0')}
      />
      {status === 'loading' ? (
        <div className="pointer-events-none absolute inset-0 flex items-center justify-center bg-page">
          <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
        </div>
      ) : null}
    </div>
  )
}

export default MonacoDiffViewer
