import { Badge, ModalShell, useUiTarget } from '@memohai/ui'
import { useLocation } from '@tanstack/react-router'
import { useState, type ReactNode } from 'react'
import type { BotSummary } from '@/data'
import { getMessages, SUPPORTED_LOCALES, useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared/bot-avatar'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import { parseSettingsHash } from '@/shared/routing'
import { SettingsNavGroups } from '@/shared/settings/SettingsNavGroups'
import { SettingsSearchList } from '@/shared/settings/SettingsSearchList'
import { sectionIcons } from './BotSectionNav'
import { getBotSettingsSectionLabel } from './labels'
import type { BotSettingsGroupDescriptor, BotSettingsPage, BotSettingsSectionId } from './types'

interface BotSettingsSidebarProps {
  readonly bot: BotSummary
  readonly groups: readonly BotSettingsGroupDescriptor[]
  readonly appAttentionCount: number
  readonly activeSection: BotSettingsSectionId
  readonly onSelect: (section: BotSettingsSectionId) => void
}

function BotSettingsSidebar({ bot, groups, appAttentionCount, activeSection, onSelect }: BotSettingsSidebarProps) {
  const m = useMessages()
  const [query, setQuery] = useState('')
  const navGroups = groups.map(({ id, sections }) => ({
    id,
    items: sections.map(({ id }) => ({
      id,
      label: getBotSettingsSectionLabel(id, m),
      icon: sectionIcons[id],
      badge: id === 'apps' && appAttentionCount > 0
        ? <Badge variant="danger" size="xs" className="ml-auto">{appAttentionCount}</Badge>
        : undefined,
    })),
  }))
  const term = query.trim().toLowerCase()
  const results = term
    ? navGroups.flatMap(({ items }) => items)
        .filter(({ id }) => id.includes(term) || SUPPORTED_LOCALES.some((locale) =>
          getBotSettingsSectionLabel(id, getMessages(locale)).toLowerCase().includes(term),
        ))
        .map((section) => ({ section, label: section.label }))
    : []

  return (
    <SettingsSearchList
      header={
        <div className="flex h-9 items-center gap-2.5 px-2.5 text-[14px] font-medium text-ink">
          <span className="grid w-[17px] shrink-0 place-content-center">
            <BotAvatar bot={bot} size={22} gazeScope="window" />
          </span>
          <span className="min-w-0 truncate" title={bot.name}>{bot.name}</span>
        </div>
      }
      query={query}
      onQueryChange={setQuery}
      results={results}
      onSelect={({ section }) => onSelect(section.id)}
    >
      <SettingsNavGroups groups={navGroups} activeSection={activeSection} onSelect={onSelect} />
    </SettingsSearchList>
  )
}

interface BotSettingsDialogProps extends Omit<BotSettingsSidebarProps, 'activeSection'> {
  readonly page: BotSettingsPage | null
  readonly onClose: () => void
  readonly renderSection: (page: BotSettingsPage) => ReactNode
}

export function BotSettingsDialog({
  page, onClose, renderSection, ...sidebar
}: BotSettingsDialogProps) {
  const m = useMessages()
  // Resume this section when workspace settings close, without stacking modal backdrops.
  const globalSettingsOpen = useLocation({ select: ({ hash }) => Boolean(parseSettingsHash(hash)) })
  const activePage = useRetainedValue(page)
  const { ref, targetProps } = useUiTarget<HTMLDivElement>(
    page && !globalSettingsOpen && sidebar.groups.length > 0 ? `bot.${page}` : undefined,
    { absolute: true },
  )
  if (!activePage) return null
  const activeSection = activePage === 'memory.advanced' ? 'memory' : activePage

  return (
    <ModalShell
      open={page !== null && !globalSettingsOpen}
      onOpenChange={(open) => { if (!open) onClose() }}
      keyboardScope="settingsOverlay"
      scrollResetKey={activeSection}
      sidebar={<BotSettingsSidebar {...sidebar} activeSection={activeSection} />}
      ariaTitle={m.chat_botSettings()}
      title={
        <>
          <span className="sr-only">{m.chat_botSettings()}, {sidebar.bot.name}: </span>
          {getBotSettingsSectionLabel(activePage, m)}
        </>
      }
    >
      <ScopedErrorBoundary resetKey={activeSection}>
        <div key={activeSection} ref={ref} {...targetProps} className="@container/pane min-w-0 rounded-card">
          {renderSection(activePage)}
        </div>
      </ScopedErrorBoundary>
    </ModalShell>
  )
}
