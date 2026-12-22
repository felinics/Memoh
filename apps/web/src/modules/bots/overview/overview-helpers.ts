import type { BotsBot } from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import { formatLocalIsoDate } from '@/shared/format'

export {
  resolveContainerLiveState,
  type ContainerLiveState,
  type ContainerStatusLike,
} from '../shared/container-state'

export {
  BOT_PERMISSION_ORDER,
  canManageBotPermissions,
  expandBotPermissions,
  hasBotPermission,
  type BotPermission,
} from '../shared/permissions'

export interface BotStatusMeta {
  readonly isCreating: boolean
  readonly isDeleting: boolean
  readonly isFailed: boolean
  readonly isPending: boolean
  readonly hasIssue: boolean
  readonly issueTitle: string
  readonly statusLabel: string
  readonly dotStatus: 'ok' | 'danger' | 'neutral'
}

export function resolveBotStatusMeta(
  bot: BotsBot | null | undefined,
  m: Messages = getMessages(),
): BotStatusMeta {
  const isCreating = bot?.status === 'creating'
  const isDeleting = bot?.status === 'deleting'
  const isFailed = bot?.status === 'failed'
  const isPending = isCreating || isDeleting
  const hasIssue = bot?.check_state === 'issue'

  const issueCount = Number(bot?.check_issue_count ?? 0)
  const issueTitle =
    issueCount > 0 ? m.bots_checks_issueCount({ count: issueCount }) : m.bots_checks_hasIssue()

  let statusLabel: string
  if (isCreating) statusLabel = m.bots_lifecycle_creating()
  else if (isDeleting) statusLabel = m.bots_lifecycle_deleting()
  else if (isFailed) statusLabel = m.bots_lifecycle_createFailed()
  else if (hasIssue) statusLabel = issueTitle
  else statusLabel = bot?.is_active ? m.bots_active() : m.bots_inactive()

  const dotStatus: 'ok' | 'danger' | 'neutral' =
    isFailed || hasIssue ? 'danger' : bot?.is_active && !isPending ? 'ok' : 'neutral'

  return {
    isCreating,
    isDeleting,
    isFailed,
    isPending,
    hasIssue,
    issueTitle,
    statusLabel,
    dotStatus,
  }
}

export function resolveBotWorkspaceBackend(
  workspaceBackend?: string | null,
): 'container' | 'remote' {
  const normalized = (workspaceBackend ?? '').trim().toLowerCase()
  return normalized === 'remote' ? 'remote' : 'container'
}

export function formatCompactCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}

export function buildLast30Days(): string[] {
  const days: string[] = []
  const cursor = new Date()
  cursor.setHours(0, 0, 0, 0)
  cursor.setDate(cursor.getDate() - 29)
  const today = new Date()
  today.setHours(0, 0, 0, 0)
  while (cursor <= today) {
    days.push(formatLocalIsoDate(cursor))
    cursor.setDate(cursor.getDate() + 1)
  }
  return days
}
