import { useState } from 'react'
import { AlertTriangle } from 'lucide-react'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogTitle,
  DialogHeader,
  Spinner,
} from '@memohai/ui'
import {
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  sdkClient,
  useCurrentTeamId,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import {
  CONTEXT_LIFECYCLE_EXPANDED_LIMIT,
  useContextLifecycle,
} from './context-metrics'
import { LifecycleChart, rangeLabel } from './LifecycleChart'

export interface ContextLifecycleKindBreakdown {
  readonly fragments?: number
  readonly images?: number
  readonly kind?: string
  readonly text_bytes?: number
  readonly token_estimate?: number
}

export interface ContextLifecycleBudgetPlan {
  readonly actual_system_cost?: number
  readonly current_request_cost?: number
  readonly estimator?: string
  readonly estimator_safety_factor_percent?: number
  readonly history_budget?: number
  readonly output_reserve?: number
  readonly output_reserve_resolution?: string
  readonly system_budget?: number
  readonly tool_defs_cost?: number
  readonly window?: number
}

export interface ContextLifecycleToolDefAccounting {
  readonly bytes?: number
  readonly name?: string
  readonly provider?: string
  readonly token_estimate?: number
}

export interface ContextLifecycleSelectionTrace {
  readonly drop_reason_tokens?: Readonly<Record<string, number>>
  readonly drop_reasons?: Readonly<Record<string, number>>
  readonly dropped?: number
  readonly selected?: number
  readonly trimmed?: number
}

export interface ContextLifecycleSnapshot {
  readonly assistant_message_id?: string
  readonly breakdown?: readonly ContextLifecycleKindBreakdown[]
  readonly budget_plan?: ContextLifecycleBudgetPlan
  readonly cache_read_tokens?: number
  readonly cache_write_tokens?: number
  readonly client_type?: string
  readonly counts?: {
    readonly fragments?: number
    readonly images?: number
    readonly messages?: number
    readonly text_bytes?: number
    readonly token_estimate?: number
  }
  readonly final_input_hash?: string
  readonly model?: string
  readonly mutations?: ReadonlyArray<{ readonly detail?: string; readonly kind?: string }>
  readonly selection?: ContextLifecycleSelectionTrace
  readonly stable_message_count?: number
  readonly stable_prefix_hash?: string
  readonly stable_prefix_token_estimate?: number
  readonly tool_defs?: readonly ContextLifecycleToolDefAccounting[]
  readonly version?: number
  readonly view?: string
}

export interface ContextLifecycleTurn {
  readonly run_id?: string
  readonly status?: string
  readonly error_code?: string
  readonly assistant_message_id?: string
  readonly created_at?: string
  readonly snapshot?: ContextLifecycleSnapshot
}

export interface ContextLifecycleAggregates {
  readonly drop_reasons?: Readonly<Record<string, number>>
  readonly mutation_kinds?: Readonly<Record<string, number>>
  readonly total_cache_read_tokens?: number
  readonly total_cache_write_tokens?: number
  readonly turns?: number
}

export interface ContextLifecycleResponse {
  readonly aggregate_scope?: string
  readonly aggregates?: ContextLifecycleAggregates
  readonly has_more?: boolean
  readonly legacy_history_may_exist?: boolean
  readonly legacy_source?: boolean
  readonly limit?: number
  readonly turns?: readonly ContextLifecycleTurn[]
}

export interface ContextLifecycleDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly sessionId: string
  readonly teamId?: string
}

async function fetchContextLifecycle(params: {
  botId: string
  sessionId: string
  limit: number
  teamId?: string
  signal?: AbortSignal
}): Promise<ContextLifecycleResponse> {
  const { data } = await sdkClient.get<{ 200: ContextLifecycleResponse }, unknown, true>({
    url: '/bots/{bot_id}/sessions/{session_id}/context-lifecycle',
    path: {
      bot_id: params.botId,
      session_id: params.sessionId,
    },
    query: {
      limit: params.limit,
    },
    headers: dataPlaneTeamHeaders(params.teamId),
    signal: params.signal,
    throwOnError: true,
  })
  return data ?? {}
}

export function ContextLifecycleDialog({
  open,
  onOpenChange,
  botId,
  sessionId,
  teamId,
}: ContextLifecycleDialogProps) {
  const m = useMessages()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId

  const normalizedBotId = botId.trim()
  const normalizedSessionId = sessionId.trim()
  const scopeKey = `${effectiveTeamId}:${normalizedBotId}:${normalizedSessionId}`
  const [expandedScope, setExpandedScope] = useState<string | null>(null)
  const expanded = open && expandedScope === scopeKey

  const lifecycleQuery = useContextLifecycle<ContextLifecycleResponse>({
    teamId: effectiveTeamId,
    botId: normalizedBotId,
    sessionId: normalizedSessionId,
    open: open && hasWorkspaceScope(effectiveTeamId),
    expanded,
    fetchLifecycle: ({ botId: bid, sessionId: sid, limit, signal }) =>
      fetchContextLifecycle({
        botId: bid,
        sessionId: sid,
        limit,
        teamId: effectiveTeamId,
        signal,
      }),
  })

  const { locale } = useLocale()
  const turns = [...(lifecycleQuery.data?.turns ?? [])]
    .sort((a, b) => (a.created_at ?? '').localeCompare(b.created_at ?? ''))
  const turnCount = turns.length
  const hasMore = Boolean(lifecycleQuery.data?.has_more)
  const hasLegacyHistory = Boolean(lifecycleQuery.data?.legacy_history_may_exist)
  const isLegacySource = Boolean(lifecycleQuery.data?.legacy_source)
  const turnCountLabel =
    turnCount === 1
      ? m.chat_lifecycle_turnCountOne()
      : m.chat_lifecycle_turnCount({ n: turnCount })

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen) {
      setExpandedScope(null)
    }
    onOpenChange(nextOpen)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent size="xl" showClose>
        <DialogHeader>
          <DialogTitle>{m.chat_lifecycle_title()}</DialogTitle>
          {lifecycleQuery.data && (
            <div className="flex flex-wrap gap-x-3 text-[12px] leading-4 text-ink-2 tabular-nums">
              <span>{turnCountLabel}</span>
              {turnCount > 1 && <span>{rangeLabel(turns, locale)}</span>}
              {isLegacySource && <span>{m.chat_lifecycle_legacySource()}</span>}
            </div>
          )}
        </DialogHeader>
        <DialogBody viewportClassName="max-h-[65vh]">
          {lifecycleQuery.isLoading ? (
            <div className="flex items-center justify-center gap-2 py-12 text-[13px] text-ink-3">
              <Spinner size="sm" />
              <span>{m.common_loading()}</span>
            </div>
          ) : lifecycleQuery.isError ? (
            <div className="flex flex-col items-center justify-center gap-3 rounded-xl bg-surface px-4 py-8 text-center">
              <AlertTriangle size={18} strokeWidth={1.7} className="text-danger" aria-hidden="true" />
              <p className="text-[13px] text-ink-2">{m.chat_lifecycle_loadFailed()}</p>
              <ErrorCorrelation error={lifecycleQuery.error} compact />
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={() => {
                  void lifecycleQuery.refetch()
                }}
              >
                {m.common_retry()}
              </Button>
            </div>
          ) : turns.length === 0 ? (
            <div className="rounded-xl bg-surface px-4 py-10 text-center text-[13px] text-ink-3">
              {m.chat_lifecycle_empty()}
            </div>
          ) : (
            <LifecycleChart
              key={scopeKey}
              turns={turns}
              pagination={hasMore && !expanded ? (
                <Button
                  type="button"
                  className="self-start"
                  variant="ghost"
                  size="sm"
                  loading={lifecycleQuery.isFetching}
                  onClick={() => setExpandedScope(scopeKey)}
                >
                  {m.chat_lifecycle_loadOlder({ n: CONTEXT_LIFECYCLE_EXPANDED_LIMIT })}
                </Button>
              ) : (hasMore || hasLegacyHistory) && (
                <p>{m.chat_lifecycle_moreTurns()}</p>
              )}
            />
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}
