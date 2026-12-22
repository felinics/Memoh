import { basenameOfPath, formatFileSize } from '@memohai/core/sidebar'
import { Download } from 'lucide-react'
import { useState } from 'react'
import { FileSheetIcon, cn } from '@memohai/ui'
import { botMediaUrl } from '@/data'
import { getLocationOrigin } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { InlineImage } from '@/shared/InlineImage'
import { ImageLightboxDialog, type LightboxMediaItem } from '@/shared/dialog/ImageLightboxDialog'
import { useMediaGallery } from './MediaGalleryContext'

const IMAGE_EXTENSIONS = new Set([
  'png',
  'jpg',
  'jpeg',
  'gif',
  'webp',
  'svg',
  'bmp',
  'ico',
  'avif',
])

export interface FileCardAttachment {
  readonly id?: string
  readonly name?: string
  readonly path?: string
  readonly url?: string
  readonly base64?: string
  readonly content_hash?: string
  readonly bot_id?: string
  readonly mime?: string
  readonly size?: number
  readonly type?: string
}

export interface FileCardProps {
  readonly attachment?: FileCardAttachment
  readonly name?: string
  readonly path?: string
  readonly mimeType?: string
  readonly size?: number | string | null
  readonly botId?: string
  readonly contentHash?: string
  readonly url?: string
  readonly base64?: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string) => void
  readonly className?: string
}

function extensionOf(name: string): string {
  const dot = name.lastIndexOf('.')
  if (dot <= 0 || dot === name.length - 1) return ''
  return name.slice(dot + 1).toLowerCase()
}

function isImageAttachment(name: string, mimeType?: string, type?: string): boolean {
  if (type === 'image') return true
  if (mimeType && mimeType.toLowerCase().startsWith('image/')) return true
  return IMAGE_EXTENSIONS.has(extensionOf(name))
}

function resolveMediaHref(params: {
  url?: string
  botId?: string
  contentHash?: string
  base64?: string
  mimeType?: string
  teamId?: string
}): string | null {
  const directUrl = params.url?.trim()
  if (directUrl) return directUrl

  const bid = params.botId?.trim()
  const hash = params.contentHash?.trim()
  if (bid && hash) {
    return botMediaUrl(bid, hash, params.teamId)
  }

  const rawBase64 = params.base64?.trim()
  if (rawBase64) {
    if (rawBase64.startsWith('data:')) return rawBase64
    return `data:${params.mimeType?.trim() || 'application/octet-stream'};base64,${rawBase64}`
  }

  return null
}

function isInternalDownloadHref(href: string): boolean {
  const trimmed = href.trim()
  if (!trimmed) return false
  if (trimmed.startsWith('/') || trimmed.startsWith('data:') || trimmed.startsWith('blob:')) {
    return true
  }
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'memoh-app:') return true
    const currentOrigin = getLocationOrigin()
    return Boolean(currentOrigin) && parsed.origin === currentOrigin
  } catch {
    return false
  }
}

export function resolveFileCardImageItem(params: {
  readonly attachment?: FileCardAttachment
  readonly name?: string
  readonly path?: string
  readonly mimeType?: string
  readonly botId?: string
  readonly contentHash?: string
  readonly url?: string
  readonly base64?: string
  readonly teamId?: string
  readonly fallbackName?: string
}): LightboxMediaItem | null {
  const resolvedPath = (params.path ?? params.attachment?.path ?? '').trim()
  const resolvedName = (
    params.name
    ?? params.attachment?.name
    ?? (resolvedPath ? basenameOfPath(resolvedPath) : '')
  ).trim() || (params.fallbackName ?? '')
  const resolvedMime = (params.mimeType ?? params.attachment?.mime ?? '').trim() || undefined
  const resolvedBotId = (params.botId ?? params.attachment?.bot_id ?? '').trim() || undefined
  const resolvedHash = (params.contentHash ?? params.attachment?.content_hash ?? '').trim() || undefined
  const resolvedType = params.attachment?.type?.trim() || undefined

  const mediaUrl = resolveMediaHref({
    url: params.url ?? params.attachment?.url,
    botId: resolvedBotId,
    contentHash: resolvedHash,
    base64: params.base64 ?? params.attachment?.base64,
    mimeType: resolvedMime,
    teamId: params.teamId,
  })

  if (!mediaUrl || !isImageAttachment(resolvedName, resolvedMime, resolvedType)) {
    return null
  }

  return {
    src: mediaUrl,
    title: resolvedName,
    downloadName: resolvedName || undefined,
    kind: 'image',
  }
}

export function FileCard({
  attachment,
  name,
  path,
  mimeType,
  size,
  botId,
  contentHash,
  url,
  base64,
  teamId,
  onOpenFile,
  className,
}: FileCardProps) {
  const m = useMessages()
  const gallery = useMediaGallery()
  const [imageErrorUrl, setImageErrorUrl] = useState<string | null>(null)
  const [lightboxOpen, setLightboxOpen] = useState(false)

  const resolvedPath = (path ?? attachment?.path ?? '').trim()
  const resolvedName = (
    name
    ?? attachment?.name
    ?? (resolvedPath ? basenameOfPath(resolvedPath) : '')
  ).trim() || m.chat_unknownMessage()
  const resolvedMime = (mimeType ?? attachment?.mime ?? '').trim() || undefined
  const resolvedSize = formatFileSize(size !== undefined ? size : attachment?.size)
  const resolvedBotId = (botId ?? attachment?.bot_id ?? '').trim() || undefined
  const resolvedHash = (contentHash ?? attachment?.content_hash ?? '').trim() || undefined
  const resolvedType = attachment?.type?.trim() || undefined

  const mediaUrl = resolveMediaHref({
    url: url ?? attachment?.url,
    botId: resolvedBotId,
    contentHash: resolvedHash,
    base64: base64 ?? attachment?.base64,
    mimeType: resolvedMime,
    teamId,
  })

  const showImagePreview = Boolean(
    mediaUrl
    && isImageAttachment(resolvedName, resolvedMime, resolvedType)
    && imageErrorUrl !== mediaUrl,
  )

  if (showImagePreview && mediaUrl) {
    return (
      <>
        <div
          className={cn(
            'group/media relative inline-block max-w-[min(360px,85%)] overflow-hidden rounded-[20px] border border-card-border bg-surface',
            className,
          )}
        >
          <button
            type="button"
            onClick={() => {
              if (gallery) {
                gallery.openMedia({
                  src: mediaUrl,
                  title: resolvedName,
                  downloadName: resolvedName,
                  kind: 'image',
                })
                return
              }
              setLightboxOpen(true)
            }}
            aria-label={`${m.common_preview()}: ${resolvedName}`}
            className="block w-full text-left outline-none focus-visible:ring-2 focus-visible:ring-accent"
          >
            <InlineImage
              src={mediaUrl}
              alt={resolvedName}
              maxHeight={280}
              onError={() => setImageErrorUrl(mediaUrl)}
              className="block w-auto max-w-full object-contain"
            />
          </button>

          <a
            href={mediaUrl}
            download={resolvedName}
            aria-label={m.bots_files_download()}
            className="absolute right-2.5 bottom-2.5 grid size-8 place-items-center rounded-full border border-card-border bg-capsule text-ink-2 opacity-0 outline-none transition-opacity duration-150 group-hover/media:opacity-100 hover:bg-capsule-hover hover:text-ink focus-visible:opacity-100 [@media(hover:none)]:opacity-100"
          >
            <Download size={15} strokeWidth={1.65} aria-hidden="true" />
          </a>
        </div>

        {!gallery && (
          <ImageLightboxDialog
            open={lightboxOpen}
            onOpenChange={setLightboxOpen}
            src={mediaUrl}
            title={resolvedName}
            downloadName={resolvedName}
          />
        )}
      </>
    )
  }

  const secondaryLabel = resolvedSize || resolvedMime || ''
  const cardInner = (
    <>
      <FileSheetIcon name={resolvedName} mimeType={resolvedMime} />
      <div className="min-w-0 flex-1">
        <div className="truncate text-[15.5px] leading-[1.35] font-medium text-ink">
          {resolvedName}
        </div>
        {secondaryLabel && (
          <div className="mt-0.5 truncate text-[13.5px] leading-[1.3] text-ink-3 tabular-nums">
            {secondaryLabel}
          </div>
        )}
      </div>
    </>
  )

  const baseCardClass = cn(
    'inline-flex w-fit min-w-[260px] max-w-[min(400px,85%)] items-center gap-3.5 rounded-[20px] border border-card-border bg-surface py-3 pr-6 pl-3.5 text-left',
    className,
  )

  if (resolvedPath && onOpenFile) {
    return (
      <button
        type="button"
        onClick={() => onOpenFile(resolvedPath)}
        className={cn(
          baseCardClass,
          'outline-none transition-colors duration-150 hover:border-card-border-hover hover:bg-capsule-hover focus-visible:border-card-border-hover focus-visible:bg-capsule-hover',
        )}
      >
        {cardInner}
      </button>
    )
  }

  if (mediaUrl) {
    const isInternal = isInternalDownloadHref(mediaUrl)
    return (
      <a
        href={mediaUrl}
        download={resolvedName}
        {...(isInternal ? {} : { target: '_blank', rel: 'noopener noreferrer' })}
        className={cn(
          baseCardClass,
          'no-underline outline-none transition-colors duration-150 hover:border-card-border-hover hover:bg-capsule-hover focus-visible:border-card-border-hover focus-visible:bg-capsule-hover',
        )}
      >
        {cardInner}
        <Download
          size={16}
          strokeWidth={1.65}
          className="ml-1 shrink-0 text-ink-3"
          aria-hidden="true"
        />
      </a>
    )
  }

  return <div className={baseCardClass}>{cardInner}</div>
}
