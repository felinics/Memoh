import { formatFileSize } from '@memohai/core/sidebar'
import { Paperclip, X } from 'lucide-react'
import {
  Badge,
  FileSheetIcon,
  IconButton,
  cn,
  touchFeedback,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import {
  LINE_COUNT_FAILED,
  LINE_COUNT_LOADING,
  type PendingAttachment,
} from '../composer/useComposerAttachments'
import { ImageLightboxDialog } from '../file-card'

export interface AttachmentStripProps {
  readonly attachments: readonly PendingAttachment[]
  readonly previewIndex: number | null
  readonly onPreviewChange: (index: number | null) => void
  readonly onRemove: (id: string) => void
  readonly className?: string
}

export function AttachmentStrip({
  attachments,
  previewIndex,
  onPreviewChange,
  onRemove,
  className,
}: AttachmentStripProps) {
  const m = useMessages()
  const imageAttachments = attachments.filter((item) => item.isImage && item.objectUrl)
  const previewAttachment =
    previewIndex !== null ? (imageAttachments[previewIndex] ?? null) : null
  const displayPreviewAttachment = useRetainedValue(previewAttachment)

  if (attachments.length === 0) return null

  return (
    <>
      <div
        data-no-pager-drag
        className={cn('mb-2 flex flex-wrap items-center gap-2 px-1 max-md:mb-0 max-md:shrink-0 max-md:flex-nowrap max-md:gap-1.5', className)}
      >
        {attachments.length > 1 && (
          <span className="flex shrink-0 items-center gap-1 text-xs text-ink-2 tabular-nums md:hidden">
            <Paperclip size={14} aria-hidden="true" />
            <span className="sr-only">{m.chat_tools_detail_attachments()}</span>
            {attachments.length}
          </span>
        )}
        {attachments.map((att) => {
          if (att.isImage && att.objectUrl) {
            const imgIdx = imageAttachments.findIndex((item) => item.id === att.id)
            return (
              <div
                key={att.id}
                className="ui-fade-in group/att relative size-14 shrink-0 overflow-hidden rounded-xl border border-card-border bg-rail max-md:flex max-md:h-auto max-md:w-auto"
              >
                <button
                  {...touchFeedback}
                  type="button"
                  onClick={() => onPreviewChange(imgIdx >= 0 ? imgIdx : null)}
                  aria-label={`${m.common_preview()}: ${att.name}`}
                  className="block size-full outline-none focus-visible:ring-2 focus-visible:ring-accent max-md:size-(--phone-hit-target)"
                >
                  <img
                    src={att.objectUrl}
                    alt={att.name}
                    className="size-full object-cover"
                  />
                </button>
                <button
                  {...touchFeedback}
                  type="button"
                  onClick={() => onRemove(att.id)}
                  aria-label={m.chat_queue_remove()}
                  className="md:absolute md:top-1 md:right-1 grid size-5 place-items-center rounded-full bg-raised/90 text-ink-2 opacity-0 outline-none transition-none group-hover/att:opacity-100 hover:bg-raised hover:text-ink focus-visible:opacity-100 [@media(hover:none)]:opacity-100 md:[@media(pointer:coarse)]:top-0.5 md:[@media(pointer:coarse)]:right-0.5 md:[@media(pointer:coarse)]:size-7 max-md:size-(--phone-hit-target) max-md:bg-transparent max-md:opacity-100"
                >
                  <X size={12} strokeWidth={1.8} aria-hidden="true" />
                </button>
              </div>
            )
          }

          const metaText =
            att.isText && att.lineCount !== null && att.lineCount !== LINE_COUNT_LOADING && att.lineCount !== LINE_COUNT_FAILED
              ? m.chat_attachmentLines({ count: att.lineCount })
              : formatFileSize(att.size)

          return (
            <div
              key={att.id}
              className="ui-fade-in group/att flex max-w-[240px] items-center gap-2.5 rounded-2xl border border-card-border bg-rail py-1.5 pr-2 pl-2.5 max-md:max-w-[min(72vw,240px)] max-md:shrink-0 max-md:gap-1.5 max-md:py-0 max-md:pr-0"
            >
              <FileSheetIcon
                name={att.name}
                mimeType={att.mimeType}
                className="h-[28px] w-[24px]"
              />
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-1.5">
                  <span className="truncate text-[13px] font-medium text-ink">
                    {att.name}
                  </span>
                  {att.source === 'paste' && (
                    <Badge size="xs" variant="surface">
                      {m.chat_pastedBadge()}
                    </Badge>
                  )}
                </div>
                {metaText && (
                  <div className="truncate text-[11.5px] text-ink-3 tabular-nums">
                    {metaText}
                  </div>
                )}
              </div>
              <IconButton
                size="xs"
                className="md:[@media(pointer:coarse)]:size-7 max-md:size-(--phone-hit-target)"
                quiet
                tip={false}
                label={m.chat_queue_remove()}
                onClick={() => onRemove(att.id)}
              >
                <X size={13} strokeWidth={1.7} aria-hidden="true" />
              </IconButton>
            </div>
          )
        })}
      </div>

      <ImageLightboxDialog
        open={Boolean(previewAttachment)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) onPreviewChange(null)
        }}
        src={displayPreviewAttachment?.objectUrl}
        title={displayPreviewAttachment?.name ?? ''}
        items={imageAttachments.map((item) => ({
          src: item.objectUrl ?? '',
          title: item.name,
          downloadName: item.name,
          kind: 'image',
        }))}
        activeIndex={previewIndex ?? 0}
        onActiveIndexChange={(nextIndex) => onPreviewChange(nextIndex)}
      />
    </>
  )
}
