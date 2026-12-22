import type {
  ChatAssistantTurn,
  ContentBlock,
  ErrorBlock,
  NoticeBlock,
  UIToolApproval,
  UIUserInput,
  WSUserInputAnswer,
} from '@memohai/core/chat-engine'
import { BellRing, Check, CircleAlert, Copy, Ellipsis, GitFork, RotateCcw } from 'lucide-react'
import { memo, useCallback, useEffect, useLayoutEffect, useState } from 'react'
import {
  Button,
  CalloutBanner,
  Collapse,
  IconButton,
  ActionMenu,
  cn,
  prefersReducedMotion,
  useCopyFeedback,
} from '@memohai/ui'
import { isNotifyNotice } from './notify-notice'
import { ACP_RESUME_FAILED, useBotQuery, useBotsQuery } from '@/data'
import { canManageBotPermissions } from '@/data/bots/permissions'
import { supportActions } from '@/data/edition-extensions'
import { useMessages, type Messages } from '@/infra/i18n'
import { formatErrorCorrelationText } from '@/shared/feedback/toast-error'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'
import { MarkdownRenderContextProvider } from '@/shared/markdown/MarkdownBody'
import {
  hasInlineTargetLinkMatch,
  TargetLinkedText,
  useTargetOrchestrator,
  type TargetLinkMatchRule,
} from '@/shared/targets'
import { FileCard } from '../file-card'
import { formatTurnTimestamp } from './format-time'
import { MarkdownContent } from './MarkdownContent'
import { finalizeReasoning, markReasoningSeen } from './reasoning-timing'
import { ToolCallGroup, type ProcessBlock } from './ToolCallBlocks'

export interface ReportIssuePayload {
  readonly subject: string
  readonly body: string
  readonly botId?: string
}

type GroupedAssistantItem =
  | { readonly kind: 'notification'; readonly key: string }
  | {
      readonly kind: 'process'
      readonly key: string
      readonly blocks: readonly ProcessBlock[]
      readonly lastBlockIndex: number
    }
  | {
      readonly kind: 'block'
      readonly key: string
      readonly block: Exclude<ContentBlock, ProcessBlock>
      readonly blockIndex: number
    }

function resolveNoticeContent(block: NoticeBlock, m: Messages): string {
  const code = block.name?.trim()
  if (code) {
    const localized = lookupErrorMessage(code, block.args, undefined, m)
    if (localized) return localized
  }
  return typeof block.content === 'string' ? block.content : ''
}

function isVisibleAssistantBlock(block: ContentBlock): boolean {
  if (block.type === 'status') return false
  if (block.type === 'tool' || block.type === 'reasoning') return true
  if (block.type === 'text' || block.type === 'command') {
    return typeof block.content === 'string' && block.content.length > 0
  }
  if (block.type === 'notice') {
    return Boolean(block.name?.trim() || (typeof block.content === 'string' && block.content.length > 0))
  }
  if (block.type === 'error') return Boolean(block.code || block.content)
  if (block.type === 'attachments') {
    return Array.isArray(block.attachments) && block.attachments.length > 0
  }
  return true
}

function getLastNonStatusIndex(blocks: readonly ContentBlock[]): number {
  for (let idx = blocks.length - 1; idx >= 0; idx -= 1) {
    const block = blocks[idx]
    if (block && block.type !== 'status' && isVisibleAssistantBlock(block)) {
      return idx
    }
  }
  return -1
}

function groupAssistantBlocks(blocks: readonly ContentBlock[]): GroupedAssistantItem[] {
  const result: GroupedAssistantItem[] = []
  let activeRun: {
    readonly key: string
    readonly blocks: ProcessBlock[]
    lastBlockIndex: number
  } | null = null

  for (let index = 0; index < blocks.length; index += 1) {
    const block = blocks[index]
    if (!block) continue

    if (block.type === 'status') {
      if (index === blocks.length - 1) {
        activeRun = null
        result.push({
          kind: 'block',
          key: `status-${block.id}-${index}`,
          block,
          blockIndex: index,
        })
      }
      continue
    }

    if (!isVisibleAssistantBlock(block)) continue

    if (isNotifyNotice(block)) {
      activeRun = null
      result.push({ kind: 'notification', key: `notification-${block.id}-${index}` })
      continue
    }

    if (block.type === 'tool' || block.type === 'reasoning') {
      if (!activeRun) {
        const firstKey = block.type === 'tool'
          ? (block.toolCallId || `t-${block.id}`)
          : `r-${block.id}`
        activeRun = {
          key: `process-${firstKey}`,
          blocks: [block],
          lastBlockIndex: index,
        }
        result.push({
          kind: 'process',
          key: activeRun.key,
          blocks: activeRun.blocks,
          lastBlockIndex: index,
        })
      } else {
        activeRun.blocks.push(block)
        activeRun.lastBlockIndex = index
        const currentGroup = result[result.length - 1]
        if (currentGroup?.kind === 'process') {
          result[result.length - 1] = {
            ...currentGroup,
            lastBlockIndex: index,
          }
        }
      }
      continue
    }

    activeRun = null
    result.push({
      kind: 'block',
      key: `${block.type}-${block.id}-${index}`,
      block,
      blockIndex: index,
    })
  }

  return result
}

function extractAssistantCopyText(turn: ChatAssistantTurn): string {
  return turn.messages
    .filter(
      (block) =>
        block.type === 'text' && typeof block.content === 'string' && block.content.trim().length > 0,
    )
    .map((block) => (block.type === 'text' && typeof block.content === 'string' ? block.content : ''))
    .join('\n\n')
}

const BYOK_PROVIDER_CODES = new Set([
  'agent.provider_auth_failed',
  'agent.provider_permission_denied',
  'agent.provider_quota_exhausted',
  'agent.provider_request_rejected',
  'agent.provider_unreachable',
])

function resolveErrorTitle(code: string, m: Messages): string {
  switch (code) {
    case 'agent.provider_quota_exhausted':
      return m.chat_errorActions_titles_providerQuota()
    case 'agent.response_timeout':
    case 'agent.tool_timeout':
      return m.chat_errorActions_titles_timeout()
    case 'agent.provider_unreachable':
      return m.chat_errorActions_titles_unreachable()
    case 'agent.provider_overloaded':
    case 'agent.provider_rate_limited':
      return m.chat_errorActions_titles_overloaded()
    case 'agent.provider_auth_failed':
    case 'agent.provider_permission_denied':
      return m.chat_errorActions_titles_auth()
    case 'agent.provider_request_rejected':
      return m.chat_errorActions_titles_rejected()
    case 'agent.response_interrupted':
      return m.chat_errorActions_titles_interrupted()
    case 'agent.empty_response':
      return m.chat_errorActions_titles_emptyResponse()
    case 'external_runtime.auth_required':
      return m.chat_errorActions_titles_agentAuth()
    default:
      if (code.startsWith('agent_credential.') || code.startsWith('agent_authorization.')) {
        return m.chat_errorActions_titles_agentAuth()
      }
      return m.chat_errorActions_titles_default()
  }
}

interface ErrorCalloutBlockProps {
  readonly block: ErrorBlock
  readonly onResetAgentSession?: () => void
  readonly botId?: string
  readonly botHandle?: string
  readonly teamId?: string
  readonly managedModel?: boolean
  readonly canManagePlan?: boolean
  readonly reveal?: boolean
  readonly onReportIssue?: (payload: ReportIssuePayload) => void
  readonly onOpenPlan?: () => void
  readonly onOpenProviders?: () => void
}

interface ErrorTargetDescriptor {
  readonly target: string
  readonly params?: Readonly<Record<string, string>>
  readonly inlinePhrase: string
  readonly actionLabel: string
}

function resolveErrorTargetDescriptor(
  code: string,
  m: Messages,
  botHandle?: string,
): ErrorTargetDescriptor | null {
  const botParams = botHandle ? { handle: botHandle } : undefined
  switch (code) {
    case 'agent.chat_model_not_configured':
      return {
        target: 'bot.model.chat-model',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botModelPrompt(),
        actionLabel: m.bots_overview_reminderAction(),
      }
    case 'external_runtime.auth_required':
      return {
        target: 'bot.agents.list',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_agentSettings(),
        actionLabel: m.targets_inlinePhrase_agentSettings(),
      }
    case 'acp.agent_not_configured':
      return {
        target: 'bot.agents.list',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_agentSetup(),
        actionLabel: m.targets_inlinePhrase_agentSettings(),
      }
    case 'acp.command_not_found':
      return {
        target: 'bot.agents.list',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_agentCommand(),
        actionLabel: m.targets_inlinePhrase_agentSettings(),
      }
    case 'agent.dependency_missing':
      return {
        target: 'bot.apps.installed',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botDependencies(),
        actionLabel: m.targets_actions_openApps(),
      }
    case 'external_agent.container_workspace_required':
      return {
        target: 'bot.container.runtime',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_containerWorkspace(),
        actionLabel: m.targets_actions_openRuntime(),
      }
    case 'slash.skill_ambiguous':
    case 'slash.skill_disabled':
      return {
        target: 'bot.skills.skills',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botSkills(),
        actionLabel: m.supermarket_skillsSection(),
      }
    case 'tts.model_not_configured':
      return {
        target: 'bot.model.tts',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botSettings(),
        actionLabel: m.bots_overview_reminderAction(),
      }
    case 'network.provider_not_configured':
      return {
        target: 'bot.model.context',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_networkProvider(),
        actionLabel: m.bots_overview_reminderAction(),
      }
    case 'hook.user_message_failed':
      return {
        target: 'bot.schedules.hooks',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_hookConfig(),
        actionLabel: m.bots_tabs_hooks(),
      }
    case 'workspace.setup_failed':
      return {
        target: 'bot.container.rebuild',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botSettings(),
        actionLabel: m.targets_actions_openRuntime(),
      }
    case 'workspace.setup_timeout':
      return {
        target: 'bot.container.runtime',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_botWorkspacePage(),
        actionLabel: m.targets_actions_openRuntime(),
      }
    case 'external_agent.account_unbound':
      return {
        target: 'settings.account.connected-accounts',
        inlinePhrase: m.targets_inlinePhrase_connectedAccounts(),
        actionLabel: m.settings_connectedAccounts_title(),
      }
    case 'agent.provider_quota_exhausted':
      return {
        target: 'bot.model.chat-model',
        params: botParams,
        inlinePhrase: m.targets_inlinePhrase_switchModels(),
        actionLabel: m.targets_actions_chooseChatModel(),
      }
    default:
      return supportActions().errorTarget?.(code, m) ?? null
  }
}

function ErrorCalloutBlock({
  block,
  onResetAgentSession,
  botId,
  botHandle,
  teamId,
  managedModel,
  canManagePlan = false,
  reveal = false,
  onReportIssue,
  onOpenPlan,
  onOpenProviders,
}: ErrorCalloutBlockProps) {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const botDetailQuery = useBotQuery(botId ?? '', { teamId, enabled: false })
  const botsListQuery = useBotsQuery({ teamId, enabled: false })
  const botPermissions =
    botDetailQuery.data?.current_user_permissions
    ?? botsListQuery.data?.items?.find((item) => item.id === botId)?.current_user_permissions
  const canManageBot = canManageBotPermissions(botPermissions)
  const { copied, copy } = useCopyFeedback(1500)
  const [detailsOpen, setDetailsOpen] = useState(false)
  const [unrolled, setUnrolled] = useState(() => !reveal || prefersReducedMotion())

  useEffect(() => {
    if (unrolled) return
    let raf2 = 0
    const raf1 = requestAnimationFrame(() => {
      raf2 = requestAnimationFrame(() => {
        setUnrolled(true)
      })
    })
    return () => {
      cancelAnimationFrame(raf1)
      if (raf2) cancelAnimationFrame(raf2)
    }
  }, [unrolled])

  const code = (block.code ?? '').trim()
  const rawContent = typeof block.content === 'string' ? block.content : ''
  const baseMessage = code
    ? (lookupErrorMessage(code, block.args, undefined, m) ?? (rawContent.trim() || m.errors_internal()))
    : rawContent

  const presentation = supportActions().presentError?.({
    code, message: baseMessage, m, canManage: canManagePlan,
    resetsAt: typeof block.args?.resets_at === 'string' ? block.args.resets_at : undefined,
    openPlan: onOpenPlan, openProviders: onOpenProviders,
    invoke: targetOrchestrator ? target => targetOrchestrator.invokeTarget({ target }) : undefined,
  })
  const title = presentation?.title ?? resolveErrorTitle(code, m)
  const description = presentation?.description ?? baseMessage
  const isByokProviderError = !presentation && managedModel === false && BYOK_PROVIDER_CODES.has(code)

  const rawErrorTarget = !presentation
    ? resolveErrorTargetDescriptor(code, m, botHandle)
    : null
  const errorTarget =
    rawErrorTarget && rawErrorTarget.target.startsWith('bot.') && !canManageBot
      ? null
      : rawErrorTarget
  const inlineRules: readonly TargetLinkMatchRule[] = errorTarget
    ? [
        {
          phrase: errorTarget.inlinePhrase,
          target: errorTarget.target,
          params: errorTarget.params,
        },
      ]
    : presentation?.rules ?? []
  const hasInlineTarget = Boolean(
    errorTarget
      && targetOrchestrator
      && hasInlineTargetLinkMatch(description, inlineRules),
  )
  const showTargetFallbackButton = Boolean(
    errorTarget
      && !hasInlineTarget
      && targetOrchestrator,
  )

  const upstreamRaw = (block.args as Record<string, unknown> | undefined)?.upstream
  const upstreamText =
    !presentation && managedModel !== true && typeof upstreamRaw === 'string'
      ? upstreamRaw.trim()
      : ''

  const correlationText = formatErrorCorrelationText(
    {
      requestId: block.request_id,
      traceId: block.trace_id,
    },
    m,
  )

  const showDetailsToggle = !presentation?.warning && Boolean(upstreamText || correlationText)
  const hasFooterRow = !presentation?.hideFooter

  const report = [
    description,
    upstreamText,
    block.request_id ? `${m.common_requestId()}: ${block.request_id}` : '',
    block.trace_id ? `${m.common_traceId()}: ${block.trace_id}` : '',
  ]
    .filter(Boolean)
    .join('\n')

  return (
    <div
      className={cn(
        'grid transition-[grid-template-rows] duration-[400ms] ease-[cubic-bezier(0.16,1,0.3,1)] motion-reduce:transition-none',
        unrolled ? 'grid-rows-[1fr]' : 'grid-rows-[0fr]',
      )}
    >
      <div className="min-h-0 overflow-hidden">
        <div
          role="alert"
          className="w-full max-w-[480px] overflow-hidden rounded-2xl border border-card-border bg-surface px-5 py-4"
        >
          <div className="flex items-start gap-2 text-[15px] leading-[22px] tracking-[-0.01em]">
            <span
              className={cn(
                'flex h-[1lh] shrink-0 items-center',
                presentation?.warning ? 'text-status-warning' : 'text-danger',
              )}
            >
              <CircleAlert size={18} strokeWidth={1.75} aria-hidden="true" />
            </span>
            <span className="min-w-0 font-semibold text-ink">{title}</span>
          </div>

          {description && (
            <p className="mt-1.5 text-[13.5px] leading-5 font-normal break-words whitespace-pre-wrap text-ink-2 select-text">
              <TargetLinkedText text={description} rules={inlineRules} />
            </p>
          )}

          {hasFooterRow && (
            <div className="mt-3.5 flex flex-wrap items-center justify-between gap-2">
              {presentation ? presentation.actions : (
                <div className="flex flex-wrap items-center gap-1.5">
                  {code === ACP_RESUME_FAILED && onResetAgentSession && (
                    <Button type="button" size="sm" variant="secondary" onClick={onResetAgentSession}>
                      {m.chat_externalAgent_resetSession()}
                    </Button>
                  )}
                  {showTargetFallbackButton && errorTarget && targetOrchestrator && (
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      onClick={() => {
                        targetOrchestrator.invokeTarget({
                          target: errorTarget.target,
                          ...(errorTarget.params ? { params: errorTarget.params } : {}),
                        })
                      }}
                    >
                      {errorTarget.actionLabel}
                    </Button>
                  )}
                  {isByokProviderError && (onOpenProviders || targetOrchestrator) ? (
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      onClick={() => {
                        if (onOpenProviders) {
                          onOpenProviders()
                          return
                        }
                        targetOrchestrator?.invokeTarget({ target: 'settings.providers' })
                      }}
                    >
                      {m.chat_errorActions_providerSettings()}
                    </Button>
                  ) : onReportIssue ? (
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      onClick={() =>
                        onReportIssue({
                          subject: description.split('\n')[0] || title,
                          body: report,
                          botId,
                        })
                      }
                    >
                      {m.chat_errorActions_feedback()}
                    </Button>
                  ) : null}
                  {report && (
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      onClick={() => {
                        void copy(report)
                      }}
                    >
                      {copied ? m.chat_errorActions_copied() : m.chat_errorActions_copy()}
                    </Button>
                  )}
                </div>
              )}

              {showDetailsToggle && (
                <button
                  type="button"
                  aria-expanded={detailsOpen}
                  onClick={() => setDetailsOpen((prev) => !prev)}
                  className="shrink-0 whitespace-nowrap text-[13px] font-normal text-ink-3 underline-offset-2 transition-colors hover:text-ink hover:underline"
                >
                  {detailsOpen
                    ? m.chat_errorActions_hideDetails()
                    : m.chat_errorActions_showDetails()}
                </button>
              )}
            </div>
          )}

          {showDetailsToggle && (
            <Collapse open={detailsOpen} unmountOnClose>
              <div className="mt-3 space-y-1.5 border-t border-line pt-3">
                {upstreamText && (
                  <p className="font-mono text-[12.5px] leading-relaxed break-words whitespace-pre-wrap text-ink-2 select-text">
                    {upstreamText}
                  </p>
                )}
                {correlationText && (
                  <p className="font-mono text-[12.5px] break-all text-ink-3 tabular-nums select-text">
                    {correlationText}
                  </p>
                )}
              </div>
            </Collapse>
          )}
        </div>
      </div>
    </div>
  )
}

interface ReplyActionsProps {
  readonly copyText: string
  readonly timestamp: string
  readonly isLatest: boolean
  readonly isBusy: boolean
  readonly canRetry: boolean
  readonly canFork: boolean
  readonly isForking: boolean
  readonly onRetry?: () => void
  readonly onFork?: () => void
}

function ReplyActions({
  copyText,
  timestamp,
  isLatest,
  isBusy,
  canRetry,
  canFork,
  isForking,
  onRetry,
  onFork,
}: ReplyActionsProps) {
  const m = useMessages()
  const { copied, copy } = useCopyFeedback(1200)
  const [menuOpen, setMenuOpen] = useState(false)

  function handleCopy() {
    if (!copyText) return
    void copy(copyText)
  }

  const formattedTime = formatTurnTimestamp(timestamp)
  const showMore = Boolean(formattedTime || canFork)
  const alwaysVisible = isLatest || menuOpen
  const actionButtonClass =
    'transition-[color,background-color] duration-150 max-md:size-(--phone-hit-target) md:active:scale-[0.92]'

  return (
    <Collapse open={!isBusy} className="-ml-1.5">
      <div
        data-reply-actions
        className={cn(
          'flex items-center gap-0.5 pt-1 transition-opacity duration-[180ms]',
          alwaysVisible
            ? 'opacity-100'
            : 'opacity-0 group-hover/turn:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100',
        )}
      >
        {copyText && (
          <IconButton
            size="md"
            quiet
            className={actionButtonClass}
            label={copied ? m.chat_errorActions_copied() : m.chat_actions_copy()}
            onClick={handleCopy}
          >
            {copied ? (
              <Check size={15} strokeWidth={1.75} aria-hidden="true" />
            ) : (
              <Copy size={15} strokeWidth={1.65} aria-hidden="true" />
            )}
          </IconButton>
        )}

        {isLatest && canRetry && onRetry && (
          <IconButton
            size="md"
            quiet
            className={actionButtonClass}
            label={m.chat_actions_retry()}
            onClick={onRetry}
          >
            <RotateCcw size={15} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        )}

        {showMore && (
          <ActionMenu
            onOpenChange={setMenuOpen}
            trigger={
              <IconButton
                size="md"
                quiet
                active={menuOpen}
                className={actionButtonClass}
                label={m.chat_actions_more()}
                tipDisabled={menuOpen}
              >
                <Ellipsis size={16} strokeWidth={1.65} aria-hidden />
              </IconButton>
            }
            title={formattedTime || undefined}
            content={{ width: 'w-[200px]' }}
            items={[canFork && onFork && {
              id: 'fork',
              label: m.chat_actions_createFork(),
              icon: <GitFork size={14} strokeWidth={1.65} aria-hidden />,
              disabled: isForking,
              onSelect: onFork,
            }]}
          />
        )}
      </div>
    </Collapse>
  )
}

function WaitingStatusSlot({
  label,
  delayAfterSend,
  dense,
}: {
  readonly label: string
  readonly delayAfterSend: boolean
  readonly dense: boolean
}) {
  const [shouldDelay] = useState(() => delayAfterSend && !prefersReducedMotion())
  const [revealed, setRevealed] = useState(() => !shouldDelay)

  useEffect(() => {
    if (!shouldDelay || revealed) return
    const raf = requestAnimationFrame(() => {
      setRevealed(true)
    })
    return () => {
      cancelAnimationFrame(raf)
    }
  }, [shouldDelay, revealed])

  return (
    <div
      data-open={revealed ? 'true' : 'false'}
      data-after-user={shouldDelay ? 'true' : 'false'}
      className="chat-typing-slot"
    >
      <div>
        <div
          className={cn(
            'flex items-center gap-1.5 py-px text-[0.9375rem] text-cop-title select-none',
            dense ? 'pb-3' : 'pb-[0.85rem]',
          )}
        >
          <span className="tool-shimmer-text">{label}</span>
        </div>
      </div>
    </div>
  )
}

export interface AssistantMessageItemProps {
  readonly message: ChatAssistantTurn
  readonly botId?: string
  readonly botHandle?: string
  readonly teamId?: string
  readonly dense?: boolean
  readonly isLatest?: boolean
  readonly isSessionStreaming?: boolean
  readonly canRetry?: boolean
  readonly canFork?: boolean
  readonly runtimeType?: string
  readonly managedModel?: boolean
  readonly canManagePlan?: boolean
  readonly isForking?: boolean
  readonly onRetry?: (turnId: string) => void
  readonly onResetAgentSession?: () => void
  readonly onFork?: (turnId: string) => void
  readonly onOpenFile?: (path: string, source?: 'markdown') => void
  readonly onOpenBrowserPreview?: (address: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onSendPrompt?: (prompt: string) => void
  readonly onReportIssue?: (payload: ReportIssuePayload) => void
  readonly onOpenPlan?: () => void
  readonly onOpenProviders?: () => void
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

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const AssistantMessageItem = memo(function AssistantMessageItem({
  message,
  botId,
  botHandle,
  teamId,
  dense = false,
  isLatest = false,
  isSessionStreaming = false,
  canRetry = false,
  canFork = false,
  runtimeType,
  managedModel,
  canManagePlan = false,
  isForking = false,
  onRetry,
  onResetAgentSession,
  onFork,
  onOpenFile,
  onOpenBrowserPreview,
  onOpenSubSession,
  onSendPrompt,
  onReportIssue,
  onOpenPlan,
  onOpenProviders,
  onRespondApproval,
  onRespondUserInput,
}: AssistantMessageItemProps) {
  const m = useMessages()
  const openMarkdownFile = useCallback((path: string) => onOpenFile?.(path, 'markdown'), [onOpenFile])
  const grouped = groupAssistantBlocks(message.messages)
  const lastNonStatusIndex = getLastNonStatusIndex(message.messages)
  const hasRunningTools = message.messages.some((block) => block.type === 'tool' && !block.done)
  const isTurnBusy = message.streaming || hasRunningTools || (isLatest && isSessionStreaming)
  const copyText = extractAssistantCopyText(message)
  const turnId = (message.turnId ?? '').trim()
  const normalizedRuntime = (runtimeType ?? '').trim().toLowerCase()
  const isNativeModelRuntime =
    !normalizedRuntime || normalizedRuntime === 'model' || normalizedRuntime === 'native'
  const isTurnForkable =
    !message.streaming
    && message.__optimistic !== true
    && (isNativeModelRuntime || message.runtimeForkable === true)

  useLayoutEffect(() => {
    if (isTurnBusy) {
      message.messages.forEach((block, index) => {
        if (block.type !== 'reasoning') return
        markReasoningSeen(message.id, block)
        if (index < lastNonStatusIndex) {
          finalizeReasoning(message.id, block)
        }
      })
    } else {
      message.messages.forEach((block) => {
        if (block.type === 'reasoning') {
          finalizeReasoning(message.id, block)
        }
      })
    }
  }, [isTurnBusy, lastNonStatusIndex, message.id, message.messages])

  const hasVisibleContent = message.messages.some((block) => {
    if (block.type === 'text') return typeof block.content === 'string' && block.content.length > 0
    if (block.type === 'reasoning') return true
    if (block.type === 'tool') return true
    if (block.type === 'attachments') {
      return Array.isArray(block.attachments) && block.attachments.length > 0
    }
    if (block.type === 'error') return Boolean(block.code || block.content)
    if (block.type === 'notice') {
      return Boolean(block.name?.trim() || (typeof block.content === 'string' && block.content.length > 0))
    }
    if (block.type === 'command') {
      return typeof block.content === 'string' && block.content.length > 0
    }
    return false
  })

  const activeStatusBlock = message.messages.findLast((block) => block.type === 'status')
  const showWaitingStatus = !hasVisibleContent && isTurnBusy
  const waitingLabel =
    activeStatusBlock?.name === 'compacting'
      ? m.chat_runtimeStatus_compacting()
      : m.chat_process_starting()

  return (
    <div
      data-msg-row={message.id}
      className={cn(
        'group/turn flex min-w-0 flex-col',
        showWaitingStatus ? 'min-h-px' : dense ? 'pb-3' : 'pb-[0.85rem]',
      )}
    >
      <div className={cn('flex min-w-0 flex-col', dense ? 'gap-3' : 'gap-[0.85rem]')}>
        {showWaitingStatus && (
          <WaitingStatusSlot
            label={waitingLabel}
            delayAfterSend={message.__optimistic === true}
            dense={dense}
          />
        )}

        {grouped.map((item, itemIdx) => {
          if (item.kind === 'notification') {
            return (
              <div
                key={item.key}
                data-slot="notify-notice"
                className="flex w-fit max-w-full flex-wrap items-center gap-x-2 gap-y-1 rounded-xl border border-card-border px-3 py-2 text-[14px]"
              >
                <span className="inline-flex items-center gap-1.5 font-medium text-ink-1">
                  <BellRing size={16} aria-hidden="true" />
                  {m.chat_notifyNotice_title()}
                </span>
                <span className="text-ink-2">{m.chat_notifyNotice_description()}</span>
              </div>
            )
          }
          if (item.kind === 'process') {
            return (
              <ToolCallGroup
                key={item.key}
                blocks={item.blocks}
                messageId={message.id}
                active={isTurnBusy && item.lastBlockIndex === lastNonStatusIndex}
                botId={botId}
                teamId={teamId}
                onOpenFile={onOpenFile}
                onOpenSubSession={onOpenSubSession}
                onRespondApproval={onRespondApproval}
                onRespondUserInput={onRespondUserInput}
              />
            )
          }

          const { block, blockIndex } = item
          const isLastVisibleBlock = blockIndex === lastNonStatusIndex
          const isLastGroupedItem = itemIdx === grouped.length - 1

          switch (block.type) {
            case 'text':
              return (
                <MarkdownRenderContextProvider
                  allowTargets
                  key={item.key}
                  botId={botId}
                  teamId={teamId}
                  onOpenWorkspaceFile={onOpenFile ? openMarkdownFile : undefined}
                  onOpenBrowserPreview={onOpenBrowserPreview}
                >
                  <MarkdownContent
                    genUiKey={JSON.stringify([message.id, item.key])}
                    content={block.content}
                    isStreaming={isTurnBusy && isLastVisibleBlock}
                    dense={dense}
                    onSendPrompt={onSendPrompt}
                  />
                </MarkdownRenderContextProvider>
              )

            case 'attachments':
              if (!Array.isArray(block.attachments) || block.attachments.length === 0) return null
              return (
                <div key={item.key} className="flex flex-wrap gap-2.5">
                  {block.attachments.map((att, attIdx) => (
                    <FileCard
                      key={att.id ?? att.content_hash ?? att.path ?? attIdx}
                      attachment={att}
                      botId={botId}
                      teamId={teamId}
                      onOpenFile={onOpenFile}
                    />
                  ))}
                </div>
              )

            case 'error':
              return (
                <ErrorCalloutBlock
                  key={item.key}
                  block={block}
                  botId={botId}
                  botHandle={botHandle}
                  teamId={teamId}
                  managedModel={managedModel}
                  canManagePlan={canManagePlan}
                  reveal={message.settled !== true && isLatest}
                  onResetAgentSession={onResetAgentSession}
                  onReportIssue={onReportIssue}
                  onOpenPlan={onOpenPlan}
                  onOpenProviders={onOpenProviders}
                />
              )

            case 'notice': {
              const description = resolveNoticeContent(block, m)
              if (!description) return null
              return (
                <CalloutBanner
                  key={item.key}
                  tone="warning"
                  description={description}
                  className="select-text"
                />
              )
            }

            case 'command':
              return (
                <div
                  key={item.key}
                  className="rounded-xl border border-card-border bg-rail px-3.5 py-2 font-mono text-[13px] text-ink-2 select-text"
                >
                  {block.content}
                </div>
              )

            case 'status':
              if (!isTurnBusy || !isLastGroupedItem) return null
              return (
                <div
                  key={item.key}
                  className="flex items-center gap-1.5 py-px text-[0.9375rem] text-cop-title select-none"
                >
                  <span className="tool-shimmer-text">
                    {block.name === 'compacting'
                      ? m.chat_runtimeStatus_compacting()
                      : m.chat_process_starting()}
                  </span>
                </div>
              )
          }
        })}
      </div>

      {(hasVisibleContent || !isTurnBusy) && (
        <ReplyActions
          copyText={copyText}
          timestamp={message.timestamp}
          isLatest={isLatest}
          isBusy={isTurnBusy}
          canRetry={Boolean(canRetry && turnId && onRetry)}
          canFork={Boolean(canFork && turnId && isTurnForkable && onFork)}
          isForking={isForking}
          onRetry={turnId && onRetry ? () => onRetry(turnId) : undefined}
          onFork={turnId && onFork ? () => onFork(turnId) : undefined}
        />
      )}
    </div>
  )
})
