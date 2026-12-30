import { useEffect, useId, useRef, useState, type KeyboardEvent } from 'react'
import type * as Monaco from 'monaco-editor'
import { basenameOfPath } from '@memohai/core/sidebar'
import { ScrollArea, cn, useIsMobileViewport } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { useTheme } from '@/shared/theme'
import {
  inferMonacoLanguage,
  loadMonaco,
  readMonacoFontFamily,
  syncMemohMonacoThemes,
} from './monaco-lazy'

export interface MonacoFileEditorProps {
  readonly value: string
  readonly path: string
  readonly readOnly?: boolean
  readonly isDirty?: boolean
  readonly className?: string
  readonly onChange?: (value: string) => void
  readonly onSave?: () => void
  readonly onCancel?: () => void
}

interface EditorCallbacks {
  readOnly: boolean
  isDirty: boolean
  onChange?: (value: string) => void
  onSave?: () => void
  onCancel?: () => void
}

function buildModelUri(monaco: typeof Monaco, instanceId: string, filePath: string): Monaco.Uri {
  const filename = basenameOfPath(filePath) || 'file.txt'
  const safeName = filename.replace(/[^a-zA-Z0-9._-]/g, '_')
  return monaco.Uri.from({
    scheme: 'memoh',
    path: `/${instanceId}/${safeName}`,
  })
}

function createScopedModel(
  monaco: typeof Monaco,
  instanceId: string,
  filePath: string,
  initialValue: string,
): Monaco.editor.ITextModel {
  const uri = buildModelUri(monaco, instanceId, filePath)
  const existing = monaco.editor.getModel(uri)
  if (existing && !existing.isDisposed()) {
    existing.dispose()
  }
  return monaco.editor.createModel(initialValue, inferMonacoLanguage(filePath), uri)
}

const MINIMAP_MIN_WIDTH = 600

function buildEditorOptions(params: {
  language: string
  readOnly: boolean
  isMobile: boolean
  showMinimap: boolean
}): Monaco.editor.IStandaloneEditorConstructionOptions {
  const { language, readOnly, isMobile, showMinimap } = params
  const wrapByDefault = isMobile || language === 'markdown' || language === 'plaintext'
  return {
    automaticLayout: true,
    minimap: { enabled: showMinimap },
    scrollBeyondLastLine: false,
    fontSize: 12.5,
    lineHeight: 21,
    fontFamily: readMonacoFontFamily(),
    readOnly,
    domReadOnly: readOnly,
    tabSize: 2,
    renderLineHighlight: 'line',
    overviewRulerBorder: false,
    hideCursorInOverviewRuler: readOnly,
    stickyScroll: { enabled: !isMobile },
    wordWrap: wrapByDefault ? 'on' : 'off',
    lineNumbers: isMobile ? 'off' : 'on',
    lineNumbersMinChars: isMobile ? 0 : 4,
    lineDecorationsWidth: isMobile ? 8 : 12,
    glyphMargin: false,
    folding: !isMobile,
    padding: isMobile ? { top: 10, bottom: 16 } : { top: 12, bottom: 16 },
    scrollbar: {
      vertical: 'auto',
      horizontal: 'auto',
      verticalScrollbarSize: 8,
      horizontalScrollbarSize: 8,
      useShadows: false,
    },
  }
}

export function MonacoFileEditor({
  value,
  path,
  readOnly = false,
  isDirty = false,
  className,
  onChange,
  onSave,
  onCancel,
}: MonacoFileEditorProps) {
  const m = useMessages()
  const { isDark } = useTheme()
  const isMobile = useIsMobileViewport()
  const rawId = useId()
  const instanceId = rawId.replace(/[^a-zA-Z0-9_-]/g, '_')

  const containerRef = useRef<HTMLDivElement | null>(null)
  const monacoRef = useRef<typeof Monaco | null>(null)
  const editorRef = useRef<Monaco.editor.IStandaloneCodeEditor | null>(null)
  const modelRef = useRef<Monaco.editor.ITextModel | null>(null)
  const modelPathRef = useRef(path)
  const suppressChangeRef = useRef(false)
  const prevReadOnlyRef = useRef(readOnly)
  const minimapEnabledRef = useRef(false)
  const initialSnapshotRef = useRef({ value, path, readOnly, isMobile })
  const callbacksRef = useRef<EditorCallbacks>({
    readOnly,
    isDirty,
    onChange,
    onSave,
    onCancel,
  })

  const [status, setStatus] = useState<'loading' | 'ready' | 'error'>('loading')

  useEffect(() => {
    callbacksRef.current = {
      readOnly,
      isDirty,
      onChange,
      onSave,
      onCancel,
    }
  }, [isDirty, onCancel, onChange, onSave, readOnly])

  useEffect(() => {
    const container = containerRef.current
    if (!container) return

    let disposed = false
    let changeDisposable: Monaco.IDisposable | null = null

    void loadMonaco()
      .then((monaco) => {
        if (disposed || !containerRef.current) return

        const initial = initialSnapshotRef.current
        const language = inferMonacoLanguage(initial.path)
        const model = createScopedModel(monaco, instanceId, initial.path, initial.value)
        const themeName = syncMemohMonacoThemes(monaco)
        const initialShowMinimap = containerRef.current.clientWidth >= MINIMAP_MIN_WIDTH
        minimapEnabledRef.current = initialShowMinimap
        const editor = monaco.editor.create(containerRef.current, {
          model,
          theme: themeName,
          ...buildEditorOptions({
            language,
            readOnly: initial.readOnly,
            isMobile: initial.isMobile,
            showMinimap: initialShowMinimap,
          }),
        })

        editor.addCommand(monaco.KeyMod.CtrlCmd | monaco.KeyCode.KeyS, () => {
          if (!callbacksRef.current.readOnly) {
            callbacksRef.current.onSave?.()
          }
        })

        changeDisposable = editor.onDidChangeModelContent(() => {
          if (suppressChangeRef.current) return
          callbacksRef.current.onChange?.(modelRef.current?.getValue() ?? '')
        })

        monacoRef.current = monaco
        editorRef.current = editor
        modelRef.current = model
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
      changeDisposable?.dispose()
      changeDisposable = null
      editorRef.current?.dispose()
      editorRef.current = null
      if (modelRef.current && !modelRef.current.isDisposed()) {
        modelRef.current.dispose()
      }
      modelRef.current = null
      monacoRef.current = null
    }
  }, [instanceId])

  useEffect(() => {
    const monaco = monacoRef.current
    const editor = editorRef.current
    const currentModel = modelRef.current
    if (status !== 'ready' || !monaco || !editor || !currentModel) return

    if (modelPathRef.current !== path) {
      const nextModel = createScopedModel(monaco, instanceId, path, value)
      suppressChangeRef.current = true
      editor.setModel(nextModel)
      suppressChangeRef.current = false
      if (!currentModel.isDisposed()) {
        currentModel.dispose()
      }
      modelRef.current = nextModel
      modelPathRef.current = path
      editor.setPosition({ lineNumber: 1, column: 1 })
      editor.setScrollTop(0)
      editor.setScrollLeft(0)
      return
    }

    if (currentModel.getValue() !== value) {
      suppressChangeRef.current = true
      if (readOnly) {
        currentModel.setValue(value)
      } else {
        currentModel.pushEditOperations(
          [],
          [{ range: currentModel.getFullModelRange(), text: value }],
          () => null,
        )
      }
      suppressChangeRef.current = false
    }
  }, [instanceId, path, readOnly, status, value])

  useEffect(() => {
    const editor = editorRef.current
    if (status !== 'ready' || !editor) return

    const language = inferMonacoLanguage(path)
    editor.updateOptions(
      buildEditorOptions({
        language,
        readOnly,
        isMobile,
        showMinimap: minimapEnabledRef.current,
      }),
    )

    if (prevReadOnlyRef.current && !readOnly) {
      editor.focus()
    }
    prevReadOnlyRef.current = readOnly
  }, [isMobile, path, readOnly, status])

  useEffect(() => {
    const container = containerRef.current
    const editor = editorRef.current
    if (status !== 'ready' || !container || !editor) return

    const syncMinimap = (width: number) => {
      const nextEnabled = width >= MINIMAP_MIN_WIDTH
      if (minimapEnabledRef.current === nextEnabled) return
      minimapEnabledRef.current = nextEnabled
      editor.updateOptions({ minimap: { enabled: nextEnabled } })
    }

    syncMinimap(container.clientWidth)

    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver((entries) => {
      const width = entries[0]?.contentRect.width ?? container.clientWidth
      syncMinimap(width)
    })
    observer.observe(container)
    return () => {
      observer.disconnect()
    }
  }, [status])

  useEffect(() => {
    const monaco = monacoRef.current
    const editor = editorRef.current
    if (status !== 'ready' || !monaco || !editor) return

    void isDark
    syncMemohMonacoThemes(monaco)
    editor.updateOptions({ fontFamily: readMonacoFontFamily() })

    if (typeof document === 'undefined' || typeof MutationObserver === 'undefined') {
      return
    }
    const observer = new MutationObserver(() => {
      syncMemohMonacoThemes(monaco)
      editor.updateOptions({ fontFamily: readMonacoFontFamily() })
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['class', 'style', 'data-theme', 'data-color-scheme'],
    })
    return () => {
      observer.disconnect()
    }
  }, [isDark, status])

  const handleContainerKeyDown = (event: KeyboardEvent<HTMLElement>) => {
    if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 's') {
      event.preventDefault()
      if (!readOnly) {
        onSave?.()
      }
      return
    }
    if (event.key === 'Escape' && !event.defaultPrevented && !readOnly) {
      event.preventDefault()
      if (!isDirty) {
        onCancel?.()
      }
    }
  }

  if (status === 'error') {
    if (!readOnly) {
      return (
        <textarea
          value={value}
          onChange={(event) => onChange?.(event.target.value)}
          onKeyDown={handleContainerKeyDown}
          spellCheck={false}
          aria-label={basenameOfPath(path) || path}
          className={cn(
            'h-full min-h-0 w-full flex-1 resize-none border-0 bg-page px-4 py-3 font-mono text-[12.5px] leading-[21px] text-ink outline-none select-text',
            className,
          )}
        />
      )
    }

    return (
      <ScrollArea
        orientation="both"
        className={cn('min-h-0 flex-1 bg-page', className)}
        viewportClassName="h-full"
      >
        <pre className="m-0 px-4 py-3 font-mono text-[12.5px] leading-[21px] whitespace-pre text-ink-2 select-text">
          {value}
        </pre>
      </ScrollArea>
    )
  }

  return (
    <div
      onKeyDown={handleContainerKeyDown}
      className={cn('relative h-full min-h-0 w-full flex-1 overflow-hidden bg-page', className)}
    >
      <div
        ref={containerRef}
        className={cn(
          'h-full w-full',
          status !== 'ready' && 'opacity-0',
        )}
      />
      {status === 'loading' ? (
        <div className="pointer-events-none absolute inset-0 flex items-center justify-center bg-page">
          <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
        </div>
      ) : null}
    </div>
  )
}

export default MonacoFileEditor
