import type {
  ChatMessage,
  UIToolApproval,
  UIUserInput,
  WSUserInputAnswer,
} from '@memohai/core/chat-engine'
import { ArrowUpRight, MessageSquare, ShieldAlert } from 'lucide-react'
import { Button, cn } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { ApprovalActions } from '../prompts/ApprovalActions'
import {
  findLatestPendingPrompt,
  selectPendingApprovals,
  type PendingPrompt,
} from '../prompts/pending-prompts'
import { getToolCallMeta, normalizeToolDetail, type CanonicalToolKind } from '../tool-calls'

const MONO_KINDS: ReadonlySet<CanonicalToolKind> = new Set([
  'exec',
  'edit',
  'write',
  'output',
  'apply_patch',
])

export interface ComposerPendingPromptBarProps {
  readonly messages: readonly ChatMessage[]
  readonly onRespondApproval?: (
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) => void
  readonly onRespondUserInput?: (
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) => void
  readonly onJumpToPrompt?: (prompt: PendingPrompt) => void
  readonly className?: string
}

export function ComposerPendingPromptBar({
  messages,
  onRespondApproval,
  onRespondUserInput,
  onJumpToPrompt,
  className,
}: ComposerPendingPromptBarProps) {
  const m = useMessages()
  const pendingApprovals = selectPendingApprovals(messages)
  const latestPrompt = findLatestPendingPrompt(messages)

  // Prioritize an active user-input prompt if it is the latest decision;
  // otherwise surface the FIFO head of actionable tool approvals.
  const activePrompt: PendingPrompt | null =
    latestPrompt?.kind === 'user_input'
      ? latestPrompt
      : pendingApprovals[0]
        ? {
            kind: 'tool_approval',
            approval: pendingApprovals[0].approval,
            block: pendingApprovals[0].block,
            turnId: pendingApprovals[0].turnId,
            messageId: pendingApprovals[0].messageId,
          }
        : latestPrompt

  if (!activePrompt) return null

  if (activePrompt.kind === 'user_input') {
    const { userInput } = activePrompt
    const firstQuestion = userInput.questions?.[0]?.text?.trim() || m.chat_tools_ask_user()
    const questionCount = userInput.questions?.length ?? 0

    return (
      <section
        role="region"
        aria-label={m.chat_panel_regionLabel()}
        data-pending-prompt-bar="user-input"
        className={cn(
          'flex flex-wrap items-center gap-2 rounded-[20px] border border-card-border bg-surface px-3.5 py-2.5 shadow-[var(--composer-shadow)]',
          className,
        )}
      >
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <MessageSquare
            size={15}
            strokeWidth={1.7}
            className="shrink-0 text-accent"
            aria-hidden="true"
          />
          <div className="min-w-0 flex-1">
            <div className="truncate text-[13.5px] font-medium text-ink">
              {firstQuestion}
            </div>
            <div className="text-[12px] text-ink-3">
              {m.chat_tools_pendingUserInput()}
              {questionCount > 1 ? ` (${questionCount})` : ''}
            </div>
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {onRespondUserInput && (
            <Button
              size="xs"
              variant="ghost"
              onClick={() => onRespondUserInput(userInput, { canceled: true })}
            >
              {m.chat_tools_cancelUserInput()}
            </Button>
          )}
          {onJumpToPrompt && (
            <Button
              size="xs"
              variant="bot-accent"
              trailingIcon={<ArrowUpRight size={13} strokeWidth={1.8} aria-hidden="true" />}
              onClick={() => onJumpToPrompt(activePrompt)}
            >
              {m.common_fillForm()}
            </Button>
          )}
        </div>
      </section>
    )
  }

  const { approval, block } = activePrompt
  const meta = getToolCallMeta(block)
  const detail = normalizeToolDetail(block)
  const actionLabel = meta.label(m)
  const isMono = MONO_KINDS.has(detail.toolKind)
  const commandPreview =
    detail.skeleton === 'code-diff'
      ? (detail.command || detail.path || detail.summary || '')
      : detail.skeleton === 'inspector'
        ? (detail.preview || detail.excerpt || '')
        : ''
  const extraCount = Math.max(0, pendingApprovals.length - 1)

  return (
    <section
      role="region"
      aria-label={m.chat_approval_region()}
      data-pending-prompt-bar="tool-approval"
      className={cn(
        'flex flex-col gap-2 rounded-[20px] border border-card-border bg-surface px-3.5 py-2.5 shadow-[var(--composer-shadow)]',
        className,
      )}
    >
      <div className="flex items-start gap-2">
        <ShieldAlert
          size={15}
          strokeWidth={1.75}
          className="mt-0.5 shrink-0 text-status-warning"
          aria-hidden="true"
        />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex min-w-0 items-baseline gap-1.5 text-[13.5px]">
            <span className="shrink-0 font-medium text-ink">{actionLabel}</span>
            {meta.target && (
              <span
                className={cn(
                  'min-w-0 truncate text-ink-2',
                  isMono && 'font-mono text-[12px]',
                )}
                title={meta.target}
              >
                {meta.target}
              </span>
            )}
          </div>
          {commandPreview && commandPreview !== meta.target && (
            <div className="line-clamp-2 rounded-md bg-rail px-2 py-1 font-mono text-[12px] text-ink-2 select-text">
              {detail.skeleton === 'code-diff' && detail.command ? `$ ${commandPreview}` : commandPreview}
            </div>
          )}
        </div>

        {onJumpToPrompt && (
          <Button
            size="xs"
            variant="ghost"
            trailingIcon={<ArrowUpRight size={13} strokeWidth={1.75} aria-hidden="true" />}
            onClick={() => onJumpToPrompt(activePrompt)}
          >
            {m.common_details()}
          </Button>
        )}
      </div>

      <div className="flex flex-wrap items-center gap-1.5">
        <span className="mr-auto text-[12px] text-ink-3">
          {approval.short_id ? `#${approval.short_id} ` : ''}
          {m.chat_tools_pendingApproval()}
          {extraCount > 0 ? ` (${m.chat_approval_moreInQueue({ count: extraCount })})` : ''}
        </span>

        {onRespondApproval && (
          <ApprovalActions approval={approval} onRespondApproval={onRespondApproval} />
        )}
      </div>
    </section>
  )
}
