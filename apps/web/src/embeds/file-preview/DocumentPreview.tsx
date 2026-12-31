import { useEffect, useRef, useState } from 'react'
import { formatFileSize } from '@memohai/core/sidebar'
import { Download } from 'lucide-react'
import { Button, FileSheetIcon, cn } from '@memohai/ui'
import { useObjectUrl } from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import {
  DOCX_EXTERNAL_LINK_MESSAGE_TYPE,
  DOCX_PREVIEW_MAX_BYTES,
  PDF_PREVIEW_MAX_BYTES,
  normalizeSafeExternalHref,
  renderDocxBlobToSrcdoc,
} from './docx-sandbox'

export interface DocumentPreviewProps {
  readonly blob: Blob
  readonly kind: 'pdf' | 'docx'
  readonly filename: string
  readonly isDownloading?: boolean
  readonly onDownload?: () => void
  readonly className?: string
}

interface DocxRenderState {
  readonly blob: Blob
  readonly srcdoc: string
  readonly error: 'invalid' | 'too-large' | null
}

const normalizedPdfBlobs = new WeakMap<Blob, Blob>()

function ensurePdfBlob(blob: Blob): Blob {
  if (blob.type === 'application/pdf') return blob
  const cached = normalizedPdfBlobs.get(blob)
  if (cached) return cached
  const wrapped = new Blob([blob], { type: 'application/pdf' })
  normalizedPdfBlobs.set(blob, wrapped)
  return wrapped
}

function createChannelToken(): string {
  if (typeof globalThis.crypto?.randomUUID === 'function') {
    return globalThis.crypto.randomUUID()
  }
  return `${Math.random().toString(36).slice(2)}-${Date.now().toString(36)}`
}

export function DocumentPreview({
  blob,
  kind,
  filename,
  isDownloading = false,
  onDownload,
  className,
}: DocumentPreviewProps) {
  const m = useMessages()
  const [channelToken] = useState(createChannelToken)
  const docxIframeRef = useRef<HTMLIFrameElement | null>(null)
  const [docxState, setDocxState] = useState<DocxRenderState | null>(null)

  const isPdfOversized = kind === 'pdf' && blob.size > PDF_PREVIEW_MAX_BYTES
  const isDocxOversized = kind === 'docx' && blob.size > DOCX_PREVIEW_MAX_BYTES

  const pdfSource =
    kind === 'pdf' && !isPdfOversized ? ensurePdfBlob(blob) : null
  const pdfUrl = useObjectUrl(pdfSource)

  useEffect(() => {
    if (kind !== 'docx' || isDocxOversized) return
    let cancelled = false

    void renderDocxBlobToSrcdoc(blob, { channelToken }).then((result) => {
      if (cancelled) return
      setDocxState(
        result.ok
          ? { blob, srcdoc: result.srcdoc, error: null }
          : { blob, srcdoc: '', error: result.reason },
      )
    })

    return () => {
      cancelled = true
    }
  }, [blob, channelToken, isDocxOversized, kind])

  useEffect(() => {
    if (kind !== 'docx') return

    const handleFrameMessage = (event: MessageEvent) => {
      const frameWindow = docxIframeRef.current?.contentWindow
      if (!frameWindow || event.source !== frameWindow || !event.data || typeof event.data !== 'object') {
        return
      }
      const payload = event.data as { type?: unknown; token?: unknown; href?: unknown }
      if (payload.type !== DOCX_EXTERNAL_LINK_MESSAGE_TYPE || payload.token !== channelToken) {
        return
      }
      const safeHref = normalizeSafeExternalHref(payload.href)
      if (!safeHref) return
      if (safeHref.toLowerCase().startsWith('mailto:')) {
        const anchor = document.createElement('a')
        anchor.href = safeHref
        anchor.rel = 'noopener noreferrer'
        anchor.click()
        return
      }
      void getBrowserHost().openExternal(safeHref)
    }

    window.addEventListener('message', handleFrameMessage)
    return () => {
      window.removeEventListener('message', handleFrameMessage)
    }
  }, [channelToken, kind])

  if (kind === 'pdf') {
    if (isPdfOversized) {
      return (
        <div
          className={cn(
            'flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center',
            className,
          )}
        >
          <FileSheetIcon name={filename} />
          <div className="space-y-0.5">
            <p className="text-[14px] font-medium text-ink">{filename}</p>
            <p className="text-[12.5px] text-ink-3">
              {m.bots_files_previewTooLarge({ size: formatFileSize(PDF_PREVIEW_MAX_BYTES) })}
            </p>
          </div>
          {onDownload ? (
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<Download size={13} aria-hidden="true" />}
              disabled={isDownloading}
              onClick={onDownload}
            >
              {isDownloading ? m.common_loading() : m.bots_files_download()}
            </Button>
          ) : null}
        </div>
      )
    }

    if (!pdfUrl) {
      return (
        <div className={cn('flex min-h-0 flex-1 items-center justify-center bg-page', className)}>
          <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
        </div>
      )
    }

    return (
      <iframe
        src={pdfUrl}
        title={filename}
        className={cn('h-full min-h-0 w-full flex-1 border-0 bg-page', className)}
      />
    )
  }

  const activeDocx = docxState?.blob === blob ? docxState : null
  const docxError = isDocxOversized ? 'too-large' : activeDocx?.error ?? null
  const isDocxLoading = !isDocxOversized && !activeDocx

  if (isDocxLoading) {
    return (
      <div className={cn('flex min-h-0 flex-1 items-center justify-center bg-page', className)}>
        <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
      </div>
    )
  }

  if (docxError || !activeDocx?.srcdoc) {
    return (
      <div
        className={cn(
          'flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center',
          className,
        )}
      >
        <FileSheetIcon name={filename} />
        <div className="space-y-0.5">
          <p className="text-[14px] font-medium text-ink">{filename}</p>
          <p className="text-[12.5px] text-ink-3">
            {docxError === 'too-large'
              ? m.bots_files_previewTooLarge({ size: formatFileSize(DOCX_PREVIEW_MAX_BYTES) })
              : m.bots_files_previewFailed()}
          </p>
        </div>
        {onDownload ? (
          <Button
            size="sm"
            variant="secondary"
            leadingIcon={<Download size={13} aria-hidden="true" />}
            disabled={isDownloading}
            onClick={onDownload}
          >
            {isDownloading ? m.common_loading() : m.bots_files_download()}
          </Button>
        ) : null}
      </div>
    )
  }

  return (
    <iframe
      ref={docxIframeRef}
      srcDoc={activeDocx.srcdoc}
      title={filename}
      sandbox="allow-scripts"
      referrerPolicy="no-referrer"
      className={cn('h-full min-h-0 w-full flex-1 border-0 bg-transparent', className)}
    />
  )
}

export default DocumentPreview
