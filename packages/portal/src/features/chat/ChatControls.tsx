import type { ChatUserMessage } from '@memoh/api-sdk';
import { IconButton } from '@memoh/ui';
import { X } from 'lucide-react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { resolveChatErrorCode } from '#shared/api/errors';
import { useMessages } from '#shared/i18n';
import type { useChatTurn } from './chatTurn';

type Turn = ReturnType<typeof useChatTurn>;

const MAX_VISIBLE_PENDING = 5;

function singleLinePreview(text: string): string {
  return text.replace(/\s+/g, ' ').trim();
}

/** Renders queued messages matching Kodex PendingSteer card layout, with per-item cancellation. */
export function PendingSteerCard({
  pending,
  cancellingId,
  onCancel,
}: {
  pending: readonly ChatUserMessage[];
  cancellingId: string | null;
  onCancel: (messageId: string) => void;
}) {
  const m = useMessages();
  if (!pending.length) return null;
  const showMore = pending.length > MAX_VISIBLE_PENDING;
  const visible = showMore ? pending.slice(0, MAX_VISIBLE_PENDING - 1) : pending;
  const hiddenCount = pending.length - visible.length;
  return (
    <div
      data-testid="chat-pending-steer"
      className="rounded-[8px] border border-line bg-surface-muted px-2.5 py-1.5 text-[13px]"
    >
      <div className="mb-0.5 text-[12px] font-semibold text-ink-2">
        {m.chat_control_pendingHeader({ count: pending.length })}
      </div>
      <ul className="space-y-0.5">
        {visible.map((item) => {
          const line = singleLinePreview(item.text);
          const busy = cancellingId === item.messageId;
          return (
            <li key={item.messageId} className="flex min-w-0 items-center gap-1.5 text-[12.5px] text-ink">
              <span className="min-w-0 flex-1 truncate" dir="auto" title={item.text}>
                <span aria-hidden="true" className="mr-1 text-ink-3">
                  ↳
                </span>
                {line}
              </span>
              <IconButton
                quiet
                size="xs"
                label={m.chat_control_cancelPending()}
                disabled={busy}
                onClick={() => onCancel(item.messageId)}
                className="shrink-0 text-ink-3 hover:text-ink"
              >
                <X size={12} aria-hidden="true" />
              </IconButton>
            </li>
          );
        })}
      </ul>
      {showMore && (
        <div className="mt-0.5 pl-2 text-[12px] text-ink-3">{m.chat_control_pendingMore({ count: hiddenCount })}</div>
      )}
    </div>
  );
}

export function ControlReceipts({ turn }: { turn: Turn }) {
  const m = useMessages();
  const { formatErrorCode } = usePortalErrorFormatter();
  const notices = new Set<string>();
  for (const { content } of turn.items) {
    if (content.case === 'failureNotice') notices.add(content.value);
  }
  return turn.receipts.map(({ messageId, admitted, kind, result }) => {
    const label =
      kind === 'compact'
        ? m.chat_control_compact()
        : kind === 'resume'
          ? m.chat_control_resume()
          : m.chat_control_config();
    let status: string = admitted ? m.chat_control_received() : m.chat_control_checking();
    if (result?.status === 'completed') status = m.chat_turn_done();
    if (result?.status === 'cancelled') status = m.chat_turn_cancelled();
    if (result?.status === 'interrupted') status = m.chat_turn_cutoff();
    if (result?.status === 'failed') {
      status = formatErrorCode(result.code ?? '', m.chat_control_failed(), { resolveErrorCode: resolveChatErrorCode });
      if (result.notice && !notices.has(result.notice)) {
        status = result.notice;
        notices.add(result.notice);
      }
    }
    return (
      <div key={messageId} className="flex items-center gap-2 px-2 text-[13px] text-ink-2">
        <span className="shrink-0 font-medium" title={messageId}>
          {label}
        </span>
        <output
          dir="auto"
          className={result?.status === 'failed' ? 'text-danger [overflow-wrap:anywhere]' : 'text-ink-2'}
        >
          {status}
        </output>
        {result && (
          <button
            type="button"
            aria-label={m.common_close()}
            className="ml-auto shrink-0 cursor-pointer rounded-control p-1 hover:bg-hover"
            onClick={() => turn.dismissReceipt(messageId)}
          >
            <X size={14} aria-hidden="true" />
          </button>
        )}
      </div>
    );
  });
}
