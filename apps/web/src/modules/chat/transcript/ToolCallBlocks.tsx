import type {
  ThinkingBlock,
  ToolCallBlock,
  UIToolApproval,
  UIUserInput,
  UIUserInputAnswer,
  UIUserInputQuestion,
  WSUserInputAnswer,
} from '@memohai/core/chat-engine'
import { ChevronRight, CircleDot, ExternalLink } from 'lucide-react'
import { memo, useState, useSyncExternalStore, type ReactNode } from 'react'
import { Button, Collapse, Input, cn } from '@memohai/ui'
import { getBrowserHost } from '@/infra/browser-host'
import { type Messages, useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { FileCard } from '../file-card'
import { ApprovalActions } from '../prompts/ApprovalActions'
import { useUserInputDraft, type UserInputDraft } from '../prompts/question-drafts'
import toolCallLabels from './tool-call-labels.json'
import {
  EXCLUDED_TOOL_GROUP_NAMES,
  getToolCallMeta,
  normalizeToolDetail,
  summarizeToolCalls,
  type CanonicalToolKind,
  type NormalizedToolDetail,
  type ToolGroupSummary,
} from '../tool-calls'
import {
  getCollapseOpen,
  groupCollapseKey,
  reasoningCollapseKey,
  setCollapseOpen,
  toolCollapseKey,
} from './process-collapse'
import {
  getReasoningDurationMs,
  subscribeReasoningTiming,
} from './reasoning-timing'

export type ProcessBlock = ToolCallBlock | ThinkingBlock

function ExpandChevron({ open, className }: { readonly open: boolean; readonly className?: string }) {
  return (
    <ChevronRight
      size={14}
      strokeWidth={1.65}
      className={cn(
        'shrink-0 transition-[transform,opacity] duration-[280ms] ease-[var(--ease-out)] group-hover:opacity-100',
        open ? 'rotate-90 opacity-100' : 'opacity-40',
        className,
      )}
      aria-hidden="true"
    />
  )
}

function ToolHeaderRow({
  open,
  onToggle,
  children,
}: {
  readonly open: boolean
  readonly onToggle: () => void
  readonly children: ReactNode
}) {
  return (
    <button
      type="button"
      aria-expanded={open}
      onClick={onToggle}
      className="tool-header-row group flex w-full items-center gap-1.5 py-px text-left text-cop-title outline-none transition-colors duration-150 select-none hover:text-ink focus-visible:text-ink"
    >
      {children}
    </button>
  )
}

function ToolCapsule({
  density = 'detail',
  className,
  children,
}: {
  readonly density?: 'compact' | 'detail'
  readonly className?: string
  readonly children: ReactNode
}) {
  return (
    <div
      className={cn(
        'rounded-[10px] border border-card-border bg-surface',
        density === 'compact' ? 'px-2.5 py-2' : 'px-3 py-2.5',
        className,
      )}
    >
      {children}
    </div>
  )
}

function summarizeToolGroup(
  summary: ToolGroupSummary,
  isActiveTense: boolean,
  m: Messages,
  fallbackStepCount = 0,
): { verb: string; details: string } {
  const { buckets, editCount, totalCount } = summary
  const fileCount = buckets.file ?? 0
  const execCount = buckets.exec ?? 0
  const searchCount = (buckets.search ?? 0) + (buckets.web ?? 0)
  const agentCount = buckets.agent ?? 0
  const scheduleCount = buckets.schedule ?? 0

  let verb: string
  if (agentCount > 0 && agentCount >= fileCount && agentCount >= execCount) {
    verb = isActiveTense ? m.chat_process_phase_agent_ing() : m.chat_process_phase_agent_done()
  } else if (editCount > 0) {
    verb = isActiveTense ? m.chat_process_phase_edit_ing() : m.chat_process_phase_edit_done()
  } else if (execCount > 0 && execCount >= fileCount) {
    verb = isActiveTense ? m.chat_process_phase_run_ing() : m.chat_process_phase_run_done()
  } else if (fileCount > 0 || searchCount > 0) {
    verb = isActiveTense ? m.chat_process_phase_browse_ing() : m.chat_process_phase_browse_done()
  } else if ((buckets.comms ?? 0) > 0) {
    verb = isActiveTense ? m.chat_process_phase_message_ing() : m.chat_process_phase_message_done()
  } else if (scheduleCount > 0) {
    verb = isActiveTense ? m.chat_process_phase_schedule_ing() : m.chat_process_phase_schedule_done()
  } else if ((buckets.media ?? 0) > 0) {
    verb = isActiveTense ? m.chat_process_phase_media_ing() : m.chat_process_phase_media_done()
  } else {
    verb = isActiveTense ? m.chat_process_phase_other_ing() : m.chat_process_phase_other_done()
  }

  const parts: string[] = []
  if (fileCount > 0) parts.push(m.chat_process_frag_fileOperations({ count: fileCount }))
  if (searchCount > 0) parts.push(m.chat_process_frag_searches({ count: searchCount }))
  if (execCount > 0) parts.push(m.chat_process_frag_commands({ count: execCount }))
  if ((buckets.comms ?? 0) > 0) parts.push(m.chat_process_frag_messages({ count: buckets.comms ?? 0 }))
  if (scheduleCount > 0) parts.push(m.chat_process_frag_schedules({ count: scheduleCount }))
  if ((buckets.media ?? 0) > 0) parts.push(m.chat_process_frag_media({ count: buckets.media ?? 0 }))
  if (agentCount > 0) parts.push(m.chat_process_frag_agents({ count: agentCount }))

  const stepCount = totalCount > 0 ? totalCount : fallbackStepCount
  const details = parts.length > 0
    ? parts.join(m.chat_process_fragmentSeparator())
    : m.chat_process_frag_steps({ count: stepCount })

  return { verb, details }
}

function UnifiedDiffPreview({ diff }: { readonly diff: string }) {
  const lines = diff.split('\n')
  return (
    <pre className="scroll-thin max-h-72 overflow-auto rounded-md bg-rail px-2.5 py-2 font-mono text-[12px] leading-relaxed select-text">
      {lines.map((line, idx) => {
        const isAdded = line.startsWith('+') && !line.startsWith('+++')
        const isRemoved = line.startsWith('-') && !line.startsWith('---')
        const isHunk = line.startsWith('@@')
        return (
          <div
            key={idx}
            className={cn(
              'whitespace-pre-wrap break-all',
              isAdded
                ? 'text-status-ok'
                : isRemoved
                  ? 'text-danger'
                  : isHunk
                    ? 'text-accent'
                    : 'text-ink-2',
            )}
          >
            {line}
          </div>
        )
      })}
    </pre>
  )
}

function hasRenderableDetail(detail: NormalizedToolDetail): boolean {
  switch (detail.skeleton) {
    case 'code-diff':
      return Boolean(
        detail.command
        || detail.diff
        || detail.content
        || detail.stdout
        || detail.stderr
        || detail.summary
        || detail.leftRunning
        || (typeof detail.exitCode === 'number' && detail.exitCode !== 0)
        || (detail.addedFiles && detail.addedFiles.length > 0)
        || (detail.modifiedFiles && detail.modifiedFiles.length > 0)
        || (detail.deletedFiles && detail.deletedFiles.length > 0)
        || (detail.expandedFiles && detail.expandedFiles.length > 0),
      )
    case 'list':
      return detail.entries.length > 0
    case 'media':
      return detail.items.length > 0 || Boolean(detail.path)
    case 'inspector':
      return Boolean(
        detail.errorText
        || (detail.isError && detail.errorCorrelation)
        || detail.title
        || detail.status
        || (typeof detail.refCount === 'number' && detail.refCount > 0)
        || detail.preview
        || detail.excerpt
        || detail.kv.length > 0
        || (detail.subItems && detail.subItems.length > 0),
      )
  }
}

interface ToolDetailBodyProps {
  readonly detail: NormalizedToolDetail
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
}

function ToolDetailBody({
  detail,
  botId,
  teamId,
  onOpenFile,
  onOpenSubSession,
}: ToolDetailBodyProps) {
  const m = useMessages()

  if (detail.skeleton === 'code-diff') {
    const patchFileList =
      (!detail.expandedFiles || detail.expandedFiles.length === 0)
        ? [
            ...(detail.addedFiles ?? []).map((path) => ({ op: 'A' as const, path })),
            ...(detail.modifiedFiles ?? []).map((path) => ({ op: 'M' as const, path })),
            ...(detail.deletedFiles ?? []).map((path) => ({ op: 'D' as const, path })),
          ]
        : []
    const nonZeroExit = typeof detail.exitCode === 'number' && detail.exitCode !== 0

    return (
      <div className="space-y-1.5 text-[12.5px] leading-relaxed">
        {detail.path && (
          <div className="flex items-center justify-between gap-2">
            {onOpenFile ? (
              <button
                type="button"
                onClick={() => onOpenFile(detail.path!)}
                className="min-w-0 truncate font-mono text-[12px] text-ink-2 underline-offset-2 hover:text-ink hover:underline"
              >
                {detail.path}
              </button>
            ) : (
              <span className="min-w-0 truncate font-mono text-[12px] text-ink-2">
                {detail.path}
              </span>
            )}
            {detail.diffCounts && (
              <span className="shrink-0 font-mono text-[11.5px] tabular-nums">
                {detail.diffCounts.added > 0 && (
                  <span className="text-status-ok">+{detail.diffCounts.added}</span>
                )}
                {detail.diffCounts.added > 0 && detail.diffCounts.removed > 0 && ' '}
                {detail.diffCounts.removed > 0 && (
                  <span className="text-danger">-{detail.diffCounts.removed}</span>
                )}
              </span>
            )}
          </div>
        )}

        {detail.command && (
          <div className="rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12.5px] whitespace-pre-wrap break-all text-ink-3 select-text">
            $ {detail.command}
          </div>
        )}

        {(nonZeroExit || detail.leftRunning) && (
          <div className="flex flex-wrap items-center gap-2 font-mono text-[12px] text-ink-3">
            {nonZeroExit && (
              <span className="text-danger">{m.chat_tools_exitCode({ code: detail.exitCode! })}</span>
            )}
            {detail.leftRunning && (
              <span>
                {detail.processId
                  ? m.chat_tools_detail_leftRunning({ pid: detail.processId })
                  : m.chat_tools_detail_leftRunningUnknownProcess()}
              </span>
            )}
          </div>
        )}

        {detail.truncated && !detail.diff && (
          <div className="rounded-md bg-rail px-2.5 py-1 text-[12px] text-ink-3">
            {m.chat_tools_detail_contentTruncated({ bytes: detail.contentBytes ?? 0 })}
          </div>
        )}

        {patchFileList.length > 0 && (
          <div className="flex flex-wrap gap-1.5 font-mono text-[12px]">
            {patchFileList.map((item) => (
              <span
                key={`${item.op}-${item.path}`}
                className="inline-flex max-w-full items-center gap-1 rounded bg-rail px-2 py-0.5 text-ink-2"
              >
                <span
                  className={cn(
                    'shrink-0 font-semibold',
                    item.op === 'A'
                      ? 'text-status-ok'
                      : item.op === 'D'
                        ? 'text-danger'
                        : 'text-ink-3',
                  )}
                >
                  {item.op}
                </span>
                {onOpenFile && item.op !== 'D' ? (
                  <button
                    type="button"
                    onClick={() => onOpenFile(item.path)}
                    className="min-w-0 truncate hover:text-ink hover:underline"
                  >
                    {item.path}
                  </button>
                ) : (
                  <span className={cn('min-w-0 truncate', item.op === 'D' && 'line-through')}>
                    {item.path}
                  </span>
                )}
              </span>
            ))}
          </div>
        )}

        {detail.expandedFiles && detail.expandedFiles.length > 0 ? (
          <div className="space-y-2">
            {detail.expandedFiles.map((file) => (
              <div key={file.path} className="space-y-1">
                <div className="flex items-center justify-between gap-2">
                  {onOpenFile ? (
                    <button
                      type="button"
                      onClick={() => onOpenFile(file.path)}
                      className="min-w-0 truncate font-mono text-[12px] text-ink-2 hover:text-ink hover:underline"
                    >
                      {file.path}
                    </button>
                  ) : (
                    <span className="min-w-0 truncate font-mono text-[12px] text-ink-2">
                      {file.path}
                    </span>
                  )}
                  {file.counts && (
                    <span className="shrink-0 font-mono text-[11.5px] tabular-nums">
                      {file.counts.added > 0 && (
                        <span className="text-status-ok">+{file.counts.added}</span>
                      )}
                      {file.counts.added > 0 && file.counts.removed > 0 && ' '}
                      {file.counts.removed > 0 && (
                        <span className="text-danger">-{file.counts.removed}</span>
                      )}
                    </span>
                  )}
                </div>
                {file.diff && <UnifiedDiffPreview diff={file.diff} />}
              </div>
            ))}
          </div>
        ) : detail.diff ? (
          <UnifiedDiffPreview diff={detail.diff} />
        ) : null}

        {detail.stdout && (
          <pre className="scroll-thin max-h-72 overflow-auto rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12.5px] leading-relaxed whitespace-pre-wrap break-all text-ink-2 select-text">
            {detail.stdout}
          </pre>
        )}

        {detail.stderr && (
          <pre className="scroll-thin max-h-48 overflow-auto rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12.5px] leading-relaxed whitespace-pre-wrap break-all text-danger select-text">
            {detail.stderr}
          </pre>
        )}

        {!detail.diff && !detail.stdout && detail.content && (
          <pre className="scroll-thin max-h-72 overflow-auto rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12.5px] leading-relaxed whitespace-pre-wrap break-all text-ink-2 select-text">
            {detail.content}
          </pre>
        )}

        {!detail.diff && !detail.stdout && !detail.content && detail.summary && (
          <div className="text-[12.5px] text-ink-2 select-text">{detail.summary}</div>
        )}
      </div>
    )
  }

  if (detail.skeleton === 'list') {
    return (
      <div className="space-y-1 text-[12.5px]">
        {detail.entries.map((entry) => {
          const canOpenSession = Boolean(entry.sessionId && onOpenSubSession)
          const canOpenUrl = Boolean(entry.url)
          return (
            <div
              key={entry.id}
              className={cn(
                'flex flex-col gap-0.5 rounded-md bg-rail px-2.5 py-1.5',
                (canOpenSession || canOpenUrl) && 'transition-colors duration-150 hover:bg-hover-soft',
              )}
            >
              <div className="flex items-center gap-1.5">
                {entry.status && (
                  <CircleDot
                    size={12}
                    className={cn(
                      'shrink-0',
                      entry.status === 'failed'
                        ? 'text-danger'
                        : entry.status === 'completed'
                          ? 'text-status-ok'
                          : 'text-accent',
                    )}
                    aria-hidden="true"
                  />
                )}
                {canOpenSession ? (
                  <button
                    type="button"
                    onClick={() => onOpenSubSession?.(entry.sessionId!)}
                    className="flex min-w-0 flex-1 items-center gap-1.5 text-left font-medium text-ink hover:underline"
                  >
                    <span className="truncate">{entry.title}</span>
                    <ExternalLink size={12} className="ml-auto shrink-0 text-ink-3" aria-hidden="true" />
                  </button>
                ) : canOpenUrl ? (
                  <button
                    type="button"
                    onClick={() => {
                      void getBrowserHost().openExternal(entry.url!).catch(() => {})
                    }}
                    className="flex min-w-0 flex-1 items-center gap-1.5 text-left font-medium text-accent hover:underline"
                  >
                    <span className="truncate">{entry.title}</span>
                    <ExternalLink size={12} className="ml-auto shrink-0 text-ink-3" aria-hidden="true" />
                  </button>
                ) : (
                  <span className="min-w-0 flex-1 truncate font-medium text-ink">
                    {entry.title}
                  </span>
                )}
                {entry.badge && (
                  <span className="shrink-0 text-[11.5px] text-ink-3 tabular-nums">
                    {entry.badge}
                  </span>
                )}
              </div>
              {entry.subtitle && (
                <p className="line-clamp-2 text-[12px] text-ink-2 select-text">{entry.subtitle}</p>
              )}
              {entry.taskId && (
                <p className="font-mono text-[11.5px] text-ink-3 select-text">{entry.taskId}</p>
              )}
              {entry.preview && (
                <pre className="scroll-thin mt-0.5 max-h-48 overflow-auto rounded bg-surface px-2 py-1 font-mono text-[12px] leading-relaxed whitespace-pre-wrap break-all text-ink-2 select-text">
                  {entry.preview}
                </pre>
              )}
              {entry.error && (
                <p className="text-[12px] text-danger select-text">{entry.error}</p>
              )}
            </div>
          )
        })}
      </div>
    )
  }

  if (detail.skeleton === 'media') {
    return (
      <div className="flex flex-wrap gap-2">
        {detail.items.map((item, idx) => (
          <FileCard
            key={item.path ?? item.src ?? idx}
            url={item.src}
            path={item.path}
            mimeType={item.mimeType}
            botId={botId}
            teamId={teamId}
            onOpenFile={onOpenFile}
          />
        ))}
      </div>
    )
  }

  const metaTags = [
    detail.provider,
    detail.format,
    !detail.isError ? detail.status : undefined,
    typeof detail.refCount === 'number' && detail.refCount > 0
      ? m.chat_tools_detail_refCount({ count: detail.refCount })
      : undefined,
  ].filter((value): value is string => Boolean(value))

  return (
    <div className="space-y-1.5 text-[12.5px]">
      {detail.isError && detail.errorText && (
        <div className="rounded-md bg-rail px-2.5 py-1.5 text-danger select-text">
          {detail.errorText}
        </div>
      )}
      {detail.isError && detail.errorCorrelation && (
        <ErrorCorrelation error={detail.errorCorrelation} compact />
      )}
      {metaTags.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5 text-[11.5px] text-ink-3">
          {metaTags.map((tag, idx) => (
            <span key={`${tag}-${idx}`} className="rounded bg-rail px-1.5 py-0.5 font-mono">
              {tag}
            </span>
          ))}
        </div>
      )}
      {detail.title && (
        <div className="font-medium text-ink select-text">{detail.title}</div>
      )}
      {detail.excerpt && (
        <p className="text-[12px] text-ink-3 italic select-text">{detail.excerpt}</p>
      )}
      {detail.kv.length > 0 && (
        <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12px]">
          {detail.kv.map((pair) => (
            <div key={pair.key} className="contents">
              <dt className="text-ink-3">{pair.key}</dt>
              <dd className="min-w-0 break-all text-ink-2 select-text">{pair.value}</dd>
            </div>
          ))}
        </dl>
      )}
      {detail.subItems && detail.subItems.length > 0 && (
        <ul className="space-y-0.5 rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12px] text-ink-2 select-text">
          {detail.subItems.map((item, idx) => (
            <li key={`${item}-${idx}`} className="truncate" title={item}>
              {item}
            </li>
          ))}
        </ul>
      )}
      {detail.preview && (
        <pre className="scroll-thin max-h-56 overflow-auto rounded-md bg-rail px-2.5 py-1.5 font-mono text-[12px] leading-relaxed whitespace-pre-wrap break-all text-ink-2 select-text">
          {detail.preview}
        </pre>
      )}
    </div>
  )
}

function formatResolvedAnswer(answer: UIUserInputAnswer, m: Messages): { text: string; muted: boolean } {
  if (answer.skipped) {
    return { text: m.chat_answers_skipped(), muted: true }
  }
  const parts: string[] = []
  if (answer.selected && answer.selected.length > 0) {
    const labels = answer.selected
      .map((opt) => opt.label?.trim() || opt.id?.trim() || '')
      .filter(Boolean)
    if (labels.length > 0) parts.push(labels.join(', '))
  }
  if (answer.custom_text?.trim()) parts.push(answer.custom_text.trim())
  if (answer.text?.trim() && answer.text.trim() !== answer.custom_text?.trim()) {
    parts.push(answer.text.trim())
  }
  if (parts.length === 0) {
    return { text: m.chat_answers_unanswered(), muted: true }
  }
  return { text: parts.join(', '), muted: false }
}

function terminalUserInputStatusLabel(status: string, m: Messages): string {
  switch (status) {
    case 'canceled':
    case 'cancelled':
      return m.chat_answers_cancelled()
    case 'expired':
      return m.chat_tools_userInputExpired()
    case 'failed':
      return m.chat_tools_userInputFailed()
    default:
      return m.chat_tools_userInputSubmitted()
  }
}

function isQuestionAnswered(question: UIUserInputQuestion, draft: UserInputDraft): boolean {
  const hasOptions = Boolean(question.options && question.options.length > 0)
  const selected = draft.selectedById[question.id] ?? []
  const text = (draft.answersById[question.id] ?? '').trim()
  if (question.kind === 'text' || !hasOptions) {
    return text.length > 0
  }
  return selected.length > 0 || text.length > 0
}

interface ApprovalToolSummary {
  readonly actionLabel: string
  readonly target?: string
  readonly monoTarget: boolean
  readonly detail?: NormalizedToolDetail
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
}

interface InlineApprovalBarProps {
  readonly approval: UIToolApproval
  readonly toolSummary?: ApprovalToolSummary
  readonly onRespondApproval: (
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) => void
}

function InlineApprovalBar({
  approval,
  toolSummary,
  onRespondApproval,
}: InlineApprovalBarProps) {
  const m = useMessages()
  const [inspectOpen, setInspectOpen] = useState(false)

  if (approval.status !== 'pending' || approval.can_approve === false) {
    return null
  }

  return (
    <div
      data-prompt-id={approval.approval_id}
      className="mt-2 space-y-2 rounded-xl border border-card-border bg-surface px-3 py-2.5"
    >
      {toolSummary && (
        <div className="space-y-1.5">
          <div className="flex items-center gap-1.5 text-[13px] text-ink">
            <span className="shrink-0 font-medium">{toolSummary.actionLabel}</span>
            {toolSummary.target && (
              <span
                className={cn(
                  'min-w-0 flex-1 truncate text-ink-2',
                  toolSummary.monoTarget && 'font-mono text-[12px]',
                )}
                title={toolSummary.target}
              >
                {toolSummary.target}
              </span>
            )}
            {toolSummary.detail && (
              <button
                type="button"
                aria-expanded={inspectOpen}
                onClick={() => setInspectOpen((prev) => !prev)}
                className="ml-auto shrink-0 text-[12px] font-medium text-accent hover:underline"
              >
                {inspectOpen ? m.chat_errorActions_hideDetails() : m.common_details()}
              </button>
            )}
          </div>
          {toolSummary.detail && (
            <Collapse open={inspectOpen} unmountOnClose>
              <div className="pt-0.5">
                <ToolDetailBody
                  detail={toolSummary.detail}
                  botId={toolSummary.botId}
                  teamId={toolSummary.teamId}
                  onOpenFile={toolSummary.onOpenFile}
                  onOpenSubSession={toolSummary.onOpenSubSession}
                />
              </div>
            </Collapse>
          )}
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2">
        <span className="mr-auto text-[13px] font-medium text-ink-2">
          {m.chat_approval_permissionRequest()}
        </span>
        <ApprovalActions approval={approval} onRespondApproval={onRespondApproval} />
      </div>
    </div>
  )
}

interface InlineUserInputBarProps {
  readonly userInput: UIUserInput
  readonly summaryLabel?: string
  readonly onRespondUserInput?: (
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) => void
}

function InlineUserInputBar({
  userInput,
  summaryLabel,
  onRespondUserInput,
}: InlineUserInputBarProps) {
  const m = useMessages()
  const promptId = userInput.user_input_id?.trim() ?? ''
  const { draft, updateDraft } = useUserInputDraft(userInput)
  const [attemptedSubmit, setAttemptedSubmit] = useState(false)

  // Resolved or non-pending state: render a compact Q&A summary instead of returning null.
  if (userInput.status !== 'pending') {
    const resolvedAnswers = userInput.answers ?? []
    const fallbackQuestions = userInput.questions ?? []
    if (resolvedAnswers.length === 0 && fallbackQuestions.length === 0) {
      return null
    }
    const statusNote = terminalUserInputStatusLabel(userInput.status, m)
    return (
      <div
        data-prompt-id={promptId || undefined}
        className="mt-2 space-y-2 rounded-xl border border-card-border bg-surface px-3 py-2.5 text-[13px]"
      >
        {resolvedAnswers.length > 0 ? (
          resolvedAnswers.map((entry, idx) => {
            const formatted = formatResolvedAnswer(entry, m)
            return (
              <div key={entry.question_id || idx} className="space-y-0.5">
                {entry.question && (
                  <div className="text-[12.5px] text-ink-3">{entry.question}</div>
                )}
                <div className={cn('text-[13.5px] select-text', formatted.muted ? 'text-ink-3' : 'text-ink')}>
                  {formatted.text}
                </div>
              </div>
            )
          })
        ) : (
          fallbackQuestions.map((question, idx) => (
            <div key={question.id || idx} className="space-y-0.5">
              <div className="text-[12.5px] text-ink-3">{question.text}</div>
              <div className="text-[13px] text-ink-3">{statusNote}</div>
            </div>
          ))
        )}
      </div>
    )
  }

  if (!updateDraft || userInput.can_respond === false || !onRespondUserInput) {
    return (
      <div
        data-prompt-id={promptId || undefined}
        className="mt-2 rounded-xl border border-card-border bg-surface px-3 py-2 text-[13px] text-ink-3"
      >
        {m.chat_tools_pendingUserInput()}
      </div>
    )
  }

  const questions = userInput.questions ?? []
  if (questions.length === 0) return null

  const missingRequiredIds = new Set(
    questions
      .filter((question) => question.required !== false && !isQuestionAnswered(question, draft))
      .map((question) => question.id),
  )
  const canSubmit = missingRequiredIds.size === 0

  function handleSelectOption(question: UIUserInputQuestion, optionId: string) {
    updateDraft?.((prev) => {
      const current = prev.selectedById[question.id] ?? []
      if (question.kind === 'multi_select') {
        const exists = current.includes(optionId)
        const nextSelected = exists
          ? current.filter((item) => item !== optionId)
          : [...current, optionId]
        const nextAnswers =
          !exists && question.custom_exclusive
            ? { ...prev.answersById, [question.id]: '' }
            : prev.answersById
        return {
          answersById: nextAnswers,
          selectedById: { ...prev.selectedById, [question.id]: nextSelected },
        }
      }
      return {
        answersById: { ...prev.answersById, [question.id]: '' },
        selectedById: { ...prev.selectedById, [question.id]: [optionId] },
      }
    })
  }

  function handleChangeText(question: UIUserInputQuestion, next: string) {
    updateDraft?.((prev) => {
      const clearSelection =
        next.trim().length > 0
        && (question.kind === 'single_select' || question.custom_exclusive === true)
      return {
        answersById: { ...prev.answersById, [question.id]: next },
        selectedById: clearSelection
          ? { ...prev.selectedById, [question.id]: [] }
          : prev.selectedById,
      }
    })
  }

  function handleSubmit() {
    setAttemptedSubmit(true)
    if (!canSubmit || !onRespondUserInput) return
    const answers: WSUserInputAnswer[] = questions.map((question) => {
      const hasOptions = Boolean(question.options && question.options.length > 0)
      const selected = draft.selectedById[question.id] ?? []
      const text = (draft.answersById[question.id] ?? '').trim()
      if (selected.length === 0 && !text) {
        return { question_id: question.id, skipped: true }
      }
      if (question.kind === 'text' || !hasOptions) {
        return { question_id: question.id, text }
      }
      return {
        question_id: question.id,
        ...(selected.length > 0 ? { option_ids: selected } : {}),
        ...(text ? { custom_text: text, text } : {}),
      }
    })
    onRespondUserInput(userInput, { answers })
  }

  function handleCancel() {
    onRespondUserInput?.(userInput, { canceled: true })
  }

  return (
    <div
      data-prompt-id={promptId || undefined}
      className="mt-2 space-y-3 rounded-xl border border-card-border bg-surface p-3"
    >
      {summaryLabel && (
        <div className="text-[12.5px] font-medium text-ink-3">{summaryLabel}</div>
      )}

      {questions.map((question) => {
        const selected = draft.selectedById[question.id] ?? []
        const hasOptions = Boolean(question.options && question.options.length > 0)
        const showTextInput =
          question.kind === 'text' || question.allow_custom === true || !hasOptions
        const isOptional = question.required === false
        const showMissingHint = attemptedSubmit && missingRequiredIds.has(question.id)

        return (
          <div key={question.id} className="space-y-1.5">
            <div className="flex items-baseline gap-1.5 text-[13.5px] font-medium text-ink">
              <span>{question.text}</span>
              {isOptional && (
                <span className="text-[12px] font-normal text-ink-3">
                  ({m.common_optional()})
                </span>
              )}
            </div>
            {hasOptions && (
              <div className="flex flex-wrap gap-1.5">
                {question.options!.map((opt) => {
                  const active = selected.includes(opt.id)
                  return (
                    <button
                      key={opt.id}
                      type="button"
                      onClick={() => handleSelectOption(question, opt.id)}
                      className={cn(
                        'rounded-full border px-3 py-1 text-[13px] transition-none',
                        active
                          ? 'border-accent bg-selected text-ink'
                          : 'border-card-border bg-rail text-ink-2 hover:bg-hover-layer hover:text-ink',
                      )}
                    >
                      {opt.label}
                    </button>
                  )
                })}
              </div>
            )}
            {showTextInput && (
              <Input
                size="sm"
                value={draft.answersById[question.id] ?? ''}
                placeholder={question.placeholder || m.chat_tools_userInputPlaceholder()}
                aria-invalid={showMissingHint || undefined}
                onValueChange={(next) => handleChangeText(question, next)}
                onKeyDown={(event) => {
                  if (event.nativeEvent.isComposing || event.keyCode === 229) return
                  if (event.key === 'Enter' && !event.shiftKey && canSubmit) {
                    event.preventDefault()
                    handleSubmit()
                  }
                }}
              />
            )}
            {showMissingHint && (
              <p role="alert" className="text-[12px] text-danger">
                {m.common_actionRequired()}
              </p>
            )}
          </div>
        )
      })}

      <div className="flex items-center justify-end gap-1.5">
        <Button size="xs" variant="ghost" onClick={handleCancel}>
          {m.chat_tools_cancelUserInput()}
        </Button>
        <Button
          size="xs"
          variant="bot-accent"
          disabled={!canSubmit}
          onClick={handleSubmit}
        >
          {m.chat_tools_submitUserInput()}
        </Button>
      </div>
    </div>
  )
}

export interface ToolCallInlineProps {
  readonly block: ToolCallBlock
  readonly messageId?: string
  readonly inGroup?: boolean
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onRespondApproval?: (
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) => void
  readonly onRespondUserInput?: (
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) => void
}

const MONO_KINDS: ReadonlySet<CanonicalToolKind> = new Set(['exec', 'edit', 'write', 'output', 'apply_patch'])

export function ToolCallInline({
  block,
  messageId = '',
  inGroup = false,
  botId,
  teamId,
  onOpenFile,
  onOpenSubSession,
  onRespondApproval,
  onRespondUserInput,
}: ToolCallInlineProps) {
  const m = useMessages()
  const collapseKey = toolCollapseKey(messageId, block)
  const pendingApproval =
    block.approval?.status === 'pending' && block.approval.can_approve !== false
  const storedOpen = getCollapseOpen(collapseKey)
  const defaultOpen = storedOpen ?? (pendingApproval && !inGroup)
  const [open, setOpen] = useState(defaultOpen)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(defaultOpen)
  }

  const effectiveOpen = storedOpen !== undefined ? open : (open || (pendingApproval && !inGroup))

  function handleToggle() {
    const next = !effectiveOpen
    setCollapseOpen(collapseKey, next)
    setOpen(next)
  }

  const meta = getToolCallMeta(block)
  const detail = normalizeToolDetail(block)
  const running = !block.done
  const expandable = (!running || Boolean(pendingApproval) || Boolean(block.backgroundTask)) && hasRenderableDetail(detail)
  const { locale } = useLocale()
  const simulated = block.result !== null && typeof block.result === 'object' && 'simulated' in block.result && block.result.simulated === true
  const actionLabel = meta.label(m)
  const showAction = !(meta.hideAction && meta.target)
  const monoTarget = MONO_KINDS.has(detail.toolKind) && !meta.hideAction

  const headerContent = (
    <>
      {simulated && <span className="shrink-0 text-ink-3">{toolCallLabels[locale]}</span>}
      {showAction && (
        <span className={cn('shrink-0', running && !meta.target && 'tool-shimmer-text')}>
          {actionLabel}
        </span>
      )}
      {meta.target && (
        <span
          className={cn(
            'min-w-0 truncate',
            monoTarget && 'font-mono text-[0.82rem]',
            running && 'tool-shimmer-text',
          )}
        >
          {meta.target}
        </span>
      )}
      {meta.diffCounts && !running && (
        <span className="shrink-0 font-mono text-[12px] tabular-nums">
          {meta.diffCounts.added > 0 && (
            <span className="text-status-ok">+{meta.diffCounts.added}</span>
          )}
          {meta.diffCounts.added > 0 && meta.diffCounts.removed > 0 && ' '}
          {meta.diffCounts.removed > 0 && (
            <span className="text-danger">-{meta.diffCounts.removed}</span>
          )}
        </span>
      )}
    </>
  )

  return (
    <div className={inGroup ? 'font-[400]' : 'text-[0.9375rem] font-[400]'}>
      {expandable ? (
        <ToolHeaderRow open={effectiveOpen} onToggle={handleToggle}>
          {headerContent}
          <ExpandChevron open={effectiveOpen} className="ml-0.5" />
        </ToolHeaderRow>
      ) : (
        <div className="flex w-full items-center gap-1.5 py-px text-cop-title transition-colors duration-150 select-none hover:text-ink">
          {headerContent}
        </div>
      )}

      {expandable && (
        <Collapse open={effectiveOpen} unmountOnClose>
          {inGroup ? (
            <div className="mt-1 mb-1">
              <ToolDetailBody
                detail={detail}
                botId={botId}
                teamId={teamId}
                onOpenFile={onOpenFile}
                onOpenSubSession={onOpenSubSession}
              />
            </div>
          ) : (
            <ToolCapsule density="detail" className="mt-1.5">
              <ToolDetailBody
                detail={detail}
                botId={botId}
                teamId={teamId}
                onOpenFile={onOpenFile}
                onOpenSubSession={onOpenSubSession}
              />
            </ToolCapsule>
          )}
        </Collapse>
      )}

      {block.approval && onRespondApproval && (
        <InlineApprovalBar approval={block.approval} onRespondApproval={onRespondApproval} />
      )}
      {block.userInput && (block.userInput.status !== 'pending' || onRespondUserInput) && (
        <InlineUserInputBar userInput={block.userInput} onRespondUserInput={onRespondUserInput} />
      )}
    </div>
  )
}

export interface ToolCallGroupProps {
  readonly blocks: readonly ProcessBlock[]
  readonly messageId?: string
  readonly active?: boolean
  readonly botId?: string
  readonly teamId?: string
  readonly onOpenFile?: (path: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onRespondApproval?: (
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) => void
  readonly onRespondUserInput?: (
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) => void
}

function formatToolSummaryText(block: ToolCallBlock, m: Messages): string {
  const meta = getToolCallMeta(block)
  return meta.hideAction && meta.target
    ? meta.target
    : [meta.label(m), meta.target].filter(Boolean).join(' ')
}

function normalizeCopLine(text: string): string {
  return text.trim().replace(/\s+/g, ' ')
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const ToolCallGroup = memo(function ToolCallGroup({
  blocks,
  messageId = '',
  active = false,
  botId,
  teamId,
  onOpenFile,
  onOpenSubSession,
  onRespondApproval,
  onRespondUserInput,
}: ToolCallGroupProps) {
  const m = useMessages()
  const collapseKey = groupCollapseKey(messageId, blocks)
  const [open, setOpen] = useState(() => getCollapseOpen(collapseKey) ?? false)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(getCollapseOpen(collapseKey) ?? false)
  }

  function handleToggle() {
    setOpen((prev) => {
      const next = !prev
      setCollapseOpen(collapseKey, next)
      return next
    })
  }

  if (blocks.length === 0) return null

  if (blocks.length === 1) {
    const single = blocks[0]!
    if (single.type === 'reasoning') {
      return (
        <ReasoningBlock
          block={single}
          messageId={messageId}
          active={active}
        />
      )
    }
    return (
      <ToolCallInline
        block={single}
        messageId={messageId}
        botId={botId}
        teamId={teamId}
        onOpenFile={onOpenFile}
        onOpenSubSession={onOpenSubSession}
        onRespondApproval={onRespondApproval}
        onRespondUserInput={onRespondUserInput}
      />
    )
  }

  const toolItems = blocks.filter((block): block is ToolCallBlock => block.type === 'tool')
  const anyToolRunning = toolItems.some((tool) => !tool.done)
  const isActiveShimmer = active || anyToolRunning

  let headerBody: ReactNode
  let headerText = ''
  if (toolItems.length === 0) {
    const label = active ? m.chat_thinkingInProgress() : m.chat_process_thought()
    headerText = label
    headerBody = (
      <span className={cn('min-w-0 truncate', isActiveShimmer && 'tool-shimmer-text')}>
        {label}
      </span>
    )
  } else if (toolItems.length === 1) {
    const loneLabel = formatToolSummaryText(toolItems[0]!, m)
    headerText = loneLabel
    headerBody = (
      <span className={cn('min-w-0 truncate', isActiveShimmer && 'tool-shimmer-text')}>
        {loneLabel}
      </span>
    )
  } else {
    const nonLoadingTools = toolItems.filter(
      (tool) =>
        !EXCLUDED_TOOL_GROUP_NAMES.has(
          (typeof tool.toolName === 'string' ? tool.toolName : '').trim().toLowerCase(),
        ),
    )
    const summarizedTools = nonLoadingTools.length > 0 ? nonLoadingTools : toolItems
    const summary = summarizeToolCalls(summarizedTools)
    const { verb, details } = summarizeToolGroup(summary, active, m, summarizedTools.length)
    headerText = [verb, details].filter(Boolean).join(' ')
    headerBody = (
      <>
        <span
          className={cn(
            'shrink-0',
            isActiveShimmer
              ? 'tool-shimmer-text'
              : 'text-ink-3 transition-colors duration-75 group-hover:text-inherit',
          )}
        >
          {verb}
        </span>
        <span className="min-w-0 truncate tabular-nums">{details}</span>
      </>
    )
  }

  let diffAdded = 0
  let diffRemoved = 0
  for (const tool of toolItems) {
    const counts = getToolCallMeta(tool).diffCounts
    if (counts) {
      diffAdded += counts.added
      diffRemoved += counts.removed
    }
  }

  const currentBlock = blocks[blocks.length - 1]
  let tickerLabel = ''
  let tickerKey = ''
  if (currentBlock?.type === 'reasoning') {
    tickerLabel = m.chat_thinkingInProgress()
    tickerKey = `r-${currentBlock.id}`
  } else if (currentBlock?.type === 'tool') {
    tickerLabel = formatToolSummaryText(currentBlock, m)
    tickerKey = `t-${currentBlock.toolCallId || currentBlock.id}`
  }
  const showTicker =
    active
    && !open
    && Boolean(tickerLabel)
    && normalizeCopLine(tickerLabel) !== normalizeCopLine(headerText)

  const pendingDecisionBlocks = toolItems.filter(
    (block) =>
      (block.approval?.status === 'pending' && block.approval.can_approve !== false)
      || (block.userInput?.status === 'pending' && block.userInput.can_respond !== false),
  )

  return (
    <div className="text-[0.9375rem] font-[400]">
      <ToolHeaderRow open={open} onToggle={handleToggle}>
        {headerBody}
        {!active && diffAdded > 0 && (
          <span className="shrink-0 font-mono text-[12px] text-status-ok tabular-nums">
            +{diffAdded}
          </span>
        )}
        {!active && diffRemoved > 0 && (
          <span className="shrink-0 font-mono text-[12px] text-danger tabular-nums">
            -{diffRemoved}
          </span>
        )}
        <ExpandChevron open={open} className="ml-0.5" />
      </ToolHeaderRow>

      <div className="grid min-w-0">
        <Collapse
          open={showTicker}
          unmountOnClose
          className="min-w-0 self-start [grid-area:1/1]"
        >
          <div className="now-line pointer-events-none relative mt-1 h-[1lh] overflow-hidden pl-px text-cop-title">
            <div key={tickerKey} className="now-roll-enter truncate">
              {tickerLabel}
            </div>
          </div>
        </Collapse>

        <Collapse open={open} unmountOnClose className="min-w-0 self-start [grid-area:1/1]">
          <ToolCapsule density="compact" className="mt-1.5 space-y-1 text-[0.875rem] leading-snug">
            {blocks.map((block, index) =>
              block.type === 'tool' ? (
                <ToolCallInline
                  key={block.toolCallId || `tool-${block.id}-${index}`}
                  block={block}
                  messageId={messageId}
                  inGroup
                  botId={botId}
                  teamId={teamId}
                  onOpenFile={onOpenFile}
                  onOpenSubSession={onOpenSubSession}
                  onRespondApproval={onRespondApproval}
                  onRespondUserInput={onRespondUserInput}
                />
              ) : (
                <ReasoningBlock
                  key={`reasoning-${block.id}-${index}`}
                  block={block}
                  messageId={messageId}
                  active={active && index === blocks.length - 1}
                  inGroup
                />
              ),
            )}
          </ToolCapsule>
        </Collapse>
      </div>

      {!open && pendingDecisionBlocks.map((block) => {
        const blockMeta = getToolCallMeta(block)
        const blockDetail = normalizeToolDetail(block)
        const blockAction = blockMeta.label(m)
        const blockSummaryLine = [blockAction, blockMeta.target].filter(Boolean).join(' ')
        return (
          <div key={`pending-${block.toolCallId || block.id}`}>
            {block.approval && onRespondApproval && (
              <InlineApprovalBar
                approval={block.approval}
                toolSummary={{
                  actionLabel: blockAction,
                  target: blockMeta.target,
                  monoTarget: MONO_KINDS.has(blockDetail.toolKind),
                  detail: hasRenderableDetail(blockDetail) ? blockDetail : undefined,
                  botId,
                  teamId,
                  onOpenFile,
                  onOpenSubSession,
                }}
                onRespondApproval={onRespondApproval}
              />
            )}
            {block.userInput && (block.userInput.status !== 'pending' || onRespondUserInput) && (
              <InlineUserInputBar
                userInput={block.userInput}
                summaryLabel={blockSummaryLine || undefined}
                onRespondUserInput={onRespondUserInput}
              />
            )}
          </div>
        )
      })}
    </div>
  )
})

export interface ReasoningBlockProps {
  readonly block: ThinkingBlock
  readonly messageId?: string
  readonly active?: boolean
  readonly inGroup?: boolean
}

export function ReasoningBlock({
  block,
  messageId = '',
  active = false,
  inGroup = false,
}: ReasoningBlockProps) {
  const m = useMessages()
  const collapseKey = reasoningCollapseKey(messageId, block)
  const [open, setOpen] = useState(() => getCollapseOpen(collapseKey) ?? false)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(getCollapseOpen(collapseKey) ?? false)
  }

  const measuredDurationMs = useSyncExternalStore(
    (listener) => subscribeReasoningTiming(messageId, block, listener),
    () => getReasoningDurationMs(messageId, block),
    () => 0,
  )
  const persistedDurationMs = block.reasoning_timing?.duration_ms
  const durationMs =
    typeof persistedDurationMs === 'number' && Number.isFinite(persistedDurationMs) && persistedDurationMs >= 0
      ? persistedDurationMs
      : measuredDurationMs

  const label = active
    ? m.chat_thinkingInProgress()
    : durationMs >= 1000
      ? m.chat_process_thoughtSeconds({ seconds: Math.max(1, Math.round(durationMs / 1000)) })
      : m.chat_process_thoughtBriefly()

  const bodyText = typeof block.content === 'string' ? block.content.trim() : ''
  const hasContent = bodyText.length > 0

  function handleToggle() {
    if (!hasContent) return
    setOpen((prev) => {
      const next = !prev
      setCollapseOpen(collapseKey, next)
      return next
    })
  }

  return (
    <div className={inGroup ? 'font-[400]' : 'text-[0.9375rem] font-[400]'}>
      {hasContent ? (
        <ToolHeaderRow open={open} onToggle={handleToggle}>
          <span className={cn('min-w-0 truncate', active && 'tool-shimmer-text')}>{label}</span>
          <ExpandChevron open={open} className="ml-0.5" />
        </ToolHeaderRow>
      ) : (
        <div className="flex items-center gap-1.5 py-px text-cop-title select-none">
          <span className={cn('min-w-0 truncate', active && 'tool-shimmer-text')}>{label}</span>
        </div>
      )}
      {hasContent && (
        <Collapse open={open} unmountOnClose>
          <div
            className={cn(
              'whitespace-pre-wrap text-ink-3 select-text',
              inGroup
                ? 'mt-1 mb-1 text-[13px] leading-snug'
                : 'mt-1.5 border-l border-line-strong pl-3 text-[13.5px] leading-relaxed',
            )}
          >
            {bodyText}
          </div>
        </Collapse>
      )}
    </div>
  )
}
