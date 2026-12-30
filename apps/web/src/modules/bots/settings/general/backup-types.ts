import { BOT_BACKUP_SECTIONS, type BackupSectionKey, type BackupSectionState } from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'

export { BOT_BACKUP_SECTIONS as BACKUP_SECTIONS, type BackupSectionKey, type BackupSectionState }

export interface BackupSectionItem {
  readonly key: BackupSectionKey
  readonly count?: number
  readonly targetCount?: number
  readonly conflict?: boolean
  readonly sensitive?: boolean
  readonly items?: readonly string[]
  readonly available?: boolean
  readonly unavailableReason?: string
}

export function getBackupSectionLabel(
  key: BackupSectionKey,
  m: Messages = getMessages(),
): string {
  switch (key) {
    case 'settings':
      return m.bots_backup_sections_settings()
    case 'models':
      return m.bots_backup_sections_models()
    case 'acl':
      return m.bots_backup_sections_acl()
    case 'channels':
      return m.bots_backup_sections_channels()
    case 'mcp':
      return m.bots_backup_sections_mcp()
    case 'schedules':
      return m.bots_backup_sections_schedules()
    case 'history':
      return m.bots_backup_sections_history()
    case 'assets':
      return m.bots_backup_sections_assets()
    case 'workspace':
      return m.bots_backup_sections_workspace()
  }
}

export function getBackupStrategyLabel(
  key: BackupSectionKey,
  strategy: BackupSectionState,
  m: Messages = getMessages(),
): string {
  switch (strategy) {
    case 'skip':
      return m.bots_backup_strategy_skip()
    case 'merge':
      return key === 'settings' || key === 'models' ? m.bots_backup_strategy_apply() : m.bots_backup_strategy_merge()
    case 'replace':
      return m.bots_backup_strategy_replace()
  }
}

export function formatBackupFileSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}
