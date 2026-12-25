import { X } from 'lucide-react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { resolveChatErrorCode } from '#shared/api/errors';
import { useMessages } from '#shared/i18n';
import type { useChatTurn } from './chatTurn';

type Turn = ReturnType<typeof useChatTurn>;

export function ControlReceipts({ turn }: { turn: Turn }) {
  const m = useMessages();
  const { formatErrorCode } = usePortalErrorFormatter();
  const notices = new Set<string>();
  for (const { content } of turn.items) {
    if (content.case === 'failureNotice') notices.add(content.value);
  }
  return turn.receipts.map(({ messageId, admitted, result }) => {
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
          {m.chat_control_config()}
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
