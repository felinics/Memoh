import { Pause, Play, Target, X } from 'lucide-react'
import { useRef } from 'react'
import { Button, ConfirmPopover, IconButton } from '@memohai/ui'
import {
  parseMemohError,
  useChangeSessionGoalMutation,
  useSessionGoalQuery,
  UserFacingError,
  type SessionControlTarget,
  type SessionGoal,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'

interface Props {
  readonly target: SessionControlTarget
  readonly disabled: boolean
  readonly resuming: boolean
  readonly resumeBlocked?: string
  readonly modelKey: string
  readonly onResume: (goal: SessionGoal, connected: () => boolean) => Promise<void>
}

export function RuntimeGoalBar({ target, disabled, resuming, resumeBlocked, modelKey, onResume }: Props) {
  const m = useMessages()
  const row = useRef<HTMLDivElement>(null)
  const changing = useRef(false)
  const update = useChangeSessionGoalMutation()
  const query = useSessionGoalQuery(target, update.isPending || resuming)
  const goal = query.isError ? null : query.data
  const error = query.error ?? update.error
  if (!goal && !error) return null
  const labels = {
    active: m.chat_goal_status_active,
    paused: m.chat_goal_status_paused,
    blocked: m.chat_goal_status_blocked,
    usageLimited: m.chat_goal_status_usageLimited,
    budgetLimited: m.chat_goal_status_budgetLimited,
    complete: m.chat_goal_status_complete,
  }
  const message = error instanceof UserFacingError ? error.message
    : lookupErrorMessage(parseMemohError(error)?.code, undefined, undefined, m)
      ?? (query.error ? m.chat_goal_loadFailed() : m.chat_goal_unconfirmed())
  const busy = update.isPending || resuming || disabled

  async function resume(previous: SessionGoal, button: HTMLElement) {
    if (busy || changing.current || resumeBlocked) return
    update.reset()
    changing.current = true
    try {
      // The trigger is replaced when the goal, model or mode changes.
      await onResume(previous, () => button.isConnected)
    } finally {
      changing.current = false
    }
  }

  function change(previous: SessionGoal, action: 'pause' | 'clear') {
    if (busy || changing.current) return
    changing.current = true
    update.mutate(
      { ...target, previous, action, connected: () => Boolean(row.current?.isConnected) },
      { onSettled: () => { changing.current = false } },
    )
  }

  return (
    <div ref={row} className="mb-2 min-w-0 px-2 text-[13px]">
      {goal && (
        <div className="flex min-w-0 items-center gap-2">
          <Target size={15} className="shrink-0 text-ink-2" aria-hidden="true" />
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-x-2 text-ink-2">
              <span>{labels[goal.status]()}</span>
              {goal.time_used_seconds !== undefined && (
                <span className="tabular-nums">{m.chat_goal_elapsed({ seconds: goal.time_used_seconds })}</span>
              )}
            </div>
            <div className="truncate text-ink" title={goal.objective}>{goal.objective}</div>
          </div>
          {goal.status === 'active' && (
            <IconButton
              size="sm"
              label={m.chat_goal_pause()}
              disabled={busy}
              onClick={() => change(goal, 'pause')}
            >
              <Pause size={15} aria-hidden="true" />
            </IconButton>
          )}
          {goal.status !== 'active' && goal.status !== 'complete' && (
            <IconButton
              key={JSON.stringify([goal.status, goal.objective, resumeBlocked, modelKey])}
              size="sm"
              label={resumeBlocked || m.chat_goal_resume()}
              disabled={busy || Boolean(resumeBlocked)}
              onClick={(event) => { void resume(goal, event.currentTarget) }}
            >
              <Play size={15} aria-hidden="true" />
            </IconButton>
          )}
          <ConfirmPopover
            key={JSON.stringify([goal.status, goal.objective])}
            title={m.chat_goal_clearConfirm()}
            description={goal.objective}
            confirmLabel={m.chat_goal_clear()}
            cancelLabel={m.common_cancel()}
            disabled={busy}
            destructive
            onConfirm={() => change(goal, 'clear')}
            trigger={
              <IconButton size="sm" label={m.chat_goal_clear()} disabled={busy}>
                <X size={15} aria-hidden="true" />
              </IconButton>
            }
          />
        </div>
      )}
      {error != null && (
        <div role="alert" className="flex items-center gap-2 text-danger">
          <span className="min-w-0 flex-1 break-words">{message}</span>
          <Button
            type="button"
            variant="ghost"
            size="xs"
            loading={query.isFetching}
            onClick={() => { update.reset(); void query.refetch() }}
          >
            {m.common_refresh()}
          </Button>
        </div>
      )}
    </div>
  )
}
