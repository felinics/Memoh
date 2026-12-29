import type { ChatAttachment } from '@memoh/api-sdk';
import { Button, IconButton, Spinner, cn } from '@memoh/ui';
import { FileText, Image as ImageIcon, Maximize2, X, ZoomIn, ZoomOut } from 'lucide-react';
import { memo, useEffect, useState } from 'react';
import { useMessages } from '#shared/i18n';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { chatClient } from './chatHistory';

export const ACCEPTED_CHAT_FILE_TYPES =
  'image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain,text/markdown,text/csv,application/json,.md,.txt,.csv,.json,.pdf';
export const MAX_CHAT_ATTACHMENTS = 8;
export const MAX_CHAT_ATTACHMENT_BYTES = 4 * 1024 * 1024;

export interface StagedAttachment {
  id: string;
  name: string;
  kind: 'image' | 'file';
  mimeType: string;
  sizeBytes: number;
  previewUrl?: string;
  attachment?: ChatAttachment;
  uploading: boolean;
  error?: string;
}

export function formatAttachmentSize(bytes: bigint | number | undefined): string {
  const value = typeof bytes === 'bigint' ? Number(bytes) : (bytes ?? 0);
  if (!Number.isFinite(value) || value <= 0) return '';
  if (value < 1024) return `${value} B`;
  if (value < 1024 * 1024) return `${(value / 1024).toFixed(1)} KB`;
  return `${(value / (1024 * 1024)).toFixed(1)} MB`;
}

function isSafePreviewUrl(url: string | undefined): url is string {
  if (!url) return false;
  return (
    url.startsWith('data:image/png;base64,') ||
    url.startsWith('data:image/jpeg;base64,') ||
    url.startsWith('data:image/gif;base64,') ||
    url.startsWith('data:image/webp;base64,') ||
    url.startsWith('blob:')
  );
}

function ImageLightbox({ src, title, onClose }: { src: string; title: string; onClose: () => void }) {
  const m = useMessages();
  const [zoom, setZoom] = useState<'fit' | number>('fit');

  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if (event.key === 'Escape') onClose();
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [onClose]);

  return (
    <dialog
      open
      aria-label={title}
      className="fixed inset-0 z-50 m-0 flex h-full w-full max-w-none flex-col border-0 bg-page/95 p-0 text-ink backdrop-blur-xs"
    >
      <div className="flex shrink-0 items-center justify-between gap-2 border-b border-line px-4 py-2">
        <div className="flex items-center gap-1.5">
          <Button type="button" size="xs" variant="ghost" onClick={onClose}>
            {m.common_close()}
          </Button>
          <Button
            type="button"
            size="xs"
            variant={zoom === 'fit' ? 'secondary' : 'ghost'}
            onClick={() => setZoom('fit')}
          >
            {m.chat_media_fit()}
          </Button>
          <Button type="button" size="xs" variant={zoom === 1 ? 'secondary' : 'ghost'} onClick={() => setZoom(1)}>
            100%
          </Button>
          <IconButton
            size="xs"
            label={m.chat_media_zoomOut()}
            onClick={() => setZoom((prev) => Math.max(0.25, (typeof prev === 'number' ? prev : 1) - 0.25))}
          >
            <ZoomOut size={14} aria-hidden="true" />
          </IconButton>
          <IconButton
            size="xs"
            label={m.chat_media_zoomIn()}
            onClick={() => setZoom((prev) => Math.min(4, (typeof prev === 'number' ? prev : 1) + 0.25))}
          >
            <ZoomIn size={14} aria-hidden="true" />
          </IconButton>
        </div>
        <span className="truncate text-[12.5px] text-ink-2">{title}</span>
      </div>
      <div className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-4">
        <img
          src={src}
          alt={title}
          style={zoom === 'fit' ? undefined : { transform: `scale(${zoom})`, transformOrigin: 'center center' }}
          className={cn(
            'rounded-sm select-none',
            zoom === 'fit' ? 'max-h-full max-w-full object-contain' : 'max-w-none',
          )}
        />
      </div>
    </dialog>
  );
}

const AttachmentImageTile = memo(function AttachmentImageTile({
  attachment,
  compact = false,
}: {
  attachment: ChatAttachment;
  compact?: boolean;
}) {
  const m = useMessages();
  const tenantId = useActiveTenantId();
  const inlineUrl = isSafePreviewUrl(attachment.url) ? attachment.url : undefined;
  const [resolvedUrl, setResolvedUrl] = useState<string | undefined>(inlineUrl);
  const [loading, setLoading] = useState(!inlineUrl && !!attachment.storageKey);
  const [failed, setFailed] = useState(false);
  const [enlarged, setEnlarged] = useState(false);

  useEffect(() => {
    if (inlineUrl) {
      setResolvedUrl(inlineUrl);
      setLoading(false);
      setFailed(false);
      return;
    }
    if (!attachment.storageKey || !tenantId) {
      setLoading(false);
      return;
    }
    const controller = new AbortController();
    let objectUrl: string | undefined;
    setLoading(true);
    setFailed(false);
    void chatClient
      .getAttachment(
        { storageKey: attachment.storageKey },
        { signal: controller.signal, headers: { [TENANT_ID_HEADER]: tenantId } },
      )
      .then((res) => {
        if (controller.signal.aborted) return;
        const blob = new Blob([new Uint8Array(res.data)], { type: res.mimeType || attachment.mimeType || 'image/png' });
        objectUrl = URL.createObjectURL(blob);
        setResolvedUrl(objectUrl);
        setLoading(false);
      })
      .catch(() => {
        if (controller.signal.aborted) return;
        setFailed(true);
        setLoading(false);
      });
    return () => {
      controller.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [attachment.mimeType, attachment.storageKey, inlineUrl, tenantId]);

  const label = attachment.name || m.chat_media_imageLabel();
  const sizeLabel = formatAttachmentSize(attachment.sizeBytes);

  if (loading) {
    return (
      <div className="flex items-center gap-2 rounded-sm border border-line bg-inset/60 px-2.5 py-2 text-[12px] text-ink-3">
        <Spinner size="sm" />
        <span className="truncate">{label}</span>
      </div>
    );
  }

  if (!resolvedUrl || failed) {
    return (
      <div className="flex items-center gap-2 rounded-sm border border-line bg-inset/60 px-2.5 py-1.5 text-[12px] text-ink-3">
        <ImageIcon size={14} aria-hidden="true" />
        <span className="truncate">{label}</span>
        {sizeLabel && <span className="shrink-0 font-mono text-[11px]">{sizeLabel}</span>}
      </div>
    );
  }

  return (
    <>
      <button
        type="button"
        onClick={() => setEnlarged(true)}
        className="group relative block overflow-hidden rounded-md border border-line bg-inset/40 text-left focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
        aria-label={m.chat_media_enlarge({ name: label })}
      >
        <img
          src={resolvedUrl}
          alt={label}
          loading="lazy"
          className={cn(
            'block rounded-md object-contain',
            compact ? 'max-h-56 max-w-xs' : 'max-h-72 max-w-full sm:max-w-md',
          )}
        />
        <span className="pointer-events-none absolute right-1.5 bottom-1.5 inline-flex items-center gap-1 rounded bg-page/85 px-1.5 py-0.5 text-[11px] text-ink-2 opacity-0 transition-opacity group-hover:opacity-100">
          <Maximize2 size={11} aria-hidden="true" />
          {label}
        </span>
      </button>
      {enlarged && <ImageLightbox src={resolvedUrl} title={label} onClose={() => setEnlarged(false)} />}
    </>
  );
});

export const ChatAttachmentList = memo(function ChatAttachmentList({
  attachments,
  compact = false,
}: {
  attachments: readonly ChatAttachment[];
  compact?: boolean;
}) {
  if (!attachments.length) return null;
  return (
    <div className="flex flex-wrap gap-2">
      {attachments.map((att, index) =>
        att.kind === 'image' ? (
          <AttachmentImageTile
            key={`${att.storageKey || att.name || 'img'}:${index}`}
            attachment={att}
            compact={compact}
          />
        ) : (
          <div
            key={`${att.storageKey || att.name || 'file'}:${index}`}
            className="inline-flex max-w-xs items-center gap-2 rounded-md border border-line bg-inset/70 px-2.5 py-1.5 text-[12px] text-ink"
          >
            <FileText size={14} className="shrink-0 text-ink-3" aria-hidden="true" />
            <span className="truncate font-medium">{att.name || 'file'}</span>
            {att.sizeBytes > 0n && (
              <span className="shrink-0 font-mono text-[11px] text-ink-3">{formatAttachmentSize(att.sizeBytes)}</span>
            )}
          </div>
        ),
      )}
    </div>
  );
});

export const ComposerAttachmentStrip = memo(function ComposerAttachmentStrip({
  items,
  onRemove,
}: {
  items: readonly StagedAttachment[];
  onRemove: (id: string) => void;
}) {
  const m = useMessages();
  if (!items.length) return null;
  return (
    <div className="flex flex-wrap gap-2 px-1 pt-1">
      {items.map((item) => (
        <div
          key={item.id}
          className={cn(
            'relative flex max-w-56 items-center gap-2 rounded-md border px-2 py-1.5 text-[12px]',
            item.error ? 'border-danger/40 bg-danger/5 text-danger' : 'border-line bg-inset/60 text-ink',
          )}
        >
          {item.kind === 'image' && item.previewUrl ? (
            <img src={item.previewUrl} alt={item.name} className="size-9 shrink-0 rounded object-cover" />
          ) : item.kind === 'image' ? (
            <ImageIcon size={16} className="shrink-0 text-ink-3" aria-hidden="true" />
          ) : (
            <FileText size={16} className="shrink-0 text-ink-3" aria-hidden="true" />
          )}
          <div className="min-w-0 flex-1">
            <p className="truncate font-medium">{item.name}</p>
            <p className="truncate text-[11px] text-ink-3">
              {item.uploading
                ? m.chat_media_uploading()
                : item.error
                  ? item.error
                  : formatAttachmentSize(item.sizeBytes)}
            </p>
          </div>
          {item.uploading && <Spinner size="sm" />}
          <IconButton size="xs" label={m.chat_media_remove({ name: item.name })} onClick={() => onRemove(item.id)}>
            <X size={13} aria-hidden="true" />
          </IconButton>
        </div>
      ))}
    </div>
  );
});
