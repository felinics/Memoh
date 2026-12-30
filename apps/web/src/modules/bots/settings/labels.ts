import { getMessages, type Messages } from '@/infra/i18n'
import { formatChannelPlatformLabel as formatSharedChannelPlatformLabel } from '@/shared/format'
import {
  resolveContainerLiveState,
  type ContainerStatusLike,
} from '../shared/container-state'
import type { BotSettingsPage } from './types'

export function getBotSettingsSectionLabel(
  id: BotSettingsPage,
  m: Messages = getMessages(),
): string {
  switch (id) {
    case 'model':
      return m.bots_overview_modelLabel()
    case 'channels':
      return m.bots_backup_sections_channels()
    case 'mcp':
      return m.bots_tabs_mcp()
    case 'agents':
      return m.bots_tabs_agents()
    case 'apps':
      return m.bots_tabs_apps()
    case 'skills':
      return m.supermarket_skillsSection()
    case 'memory':
      return m.bots_tabs_memory()
    case 'memory.advanced':
      return m.bots_memory_advanced_pageTitle()
    case 'container':
      return m.v15_workspace_computer()
    case 'access':
      return m.bots_tabs_access()
    case 'schedules':
      return m.bots_tabs_schedule()
    case 'advanced':
      return m.bots_tabs_advanced()
  }
}

export type ContainerRuntimeStateLike = ContainerStatusLike

/**
 * True only when the container itself is running AND its runtime task has not stopped.
 * Prevents zombie containers (`status === 'running' && task_running === false`) from
 * showing as healthy/running.
 */
export function isContainerTrulyRunning(
  container: ContainerRuntimeStateLike | null | undefined,
  metricsTaskRunning?: boolean | null,
): boolean {
  return resolveContainerLiveState(container, metricsTaskRunning).isRunning
}

export function isContainerTaskStopped(
  container: ContainerRuntimeStateLike | null | undefined,
  metricsTaskRunning?: boolean | null,
): boolean {
  return resolveContainerLiveState(container, metricsTaskRunning).isZombie
}

export function formatContainerStatusLabel(
  status?: string | null,
  taskRunning?: boolean | null,
  m: Messages = getMessages(),
): string {
  const normalized = status?.trim().toLowerCase() ?? ''
  if (!normalized || normalized === 'offline') return m.runtimes_status_offline()
  if (normalized === 'running') {
    if (taskRunning === false) return m.bots_container_statusStopped()
    return m.bots_container_statusRunning()
  }
  if (normalized === 'stopped') return m.bots_container_statusStopped()
  if (normalized === 'exited') return m.bots_container_statusExited()
  if (normalized === 'paused' || normalized === 'sleeping') return m.bots_container_statusPaused()
  if (normalized === 'created') return m.bots_container_statusCreated()
  if (normalized === 'starting' || normalized === 'creating') {
    return m.bots_desktop_summaryPreparing()
  }
  if (normalized === 'stopping') return m.common_loading()
  if (normalized === 'error' || normalized === 'failed') return m.common_toast_error()
  return m.bots_container_statusUnknown()
}

export function formatChannelPlatformLabel(
  platform?: string | null,
  m: Messages = getMessages(),
): string {
  return formatSharedChannelPlatformLabel(platform, {
    fallback: m.bots_backup_sections_channels(),
    m,
  })
}

export function formatShortModelName(rawName: string): string {
  const trimmed = rawName.trim()
  if (!trimmed) return ''
  const slashIdx = trimmed.lastIndexOf('/')
  const afterSlash = slashIdx >= 0 && slashIdx < trimmed.length - 1
    ? trimmed.slice(slashIdx + 1)
    : trimmed
  return afterSlash.replace(/^Claude\s+/i, '')
}
