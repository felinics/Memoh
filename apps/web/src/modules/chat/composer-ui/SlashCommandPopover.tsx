import type { RequestedSkillSelection } from '@memohai/core/chat-engine'
import { Sparkles, Terminal, Zap } from 'lucide-react'
import { ScrollArea, cn, touchFeedback } from '@memohai/ui'
import type { SessionCommand } from '@/data'
import { commandDescription } from '../composer/runtime-commands'
import { useMessages, type Messages } from '@/infra/i18n'

export type SlashCommandGroup = 'quick' | 'agent' | 'skill'

export interface SlashCommandItem {
  readonly id: string
  readonly group: SlashCommandGroup
  readonly name: string
  readonly label: string
  readonly description?: string
  readonly insertText: string
  readonly submitImmediately?: boolean
  readonly skill?: RequestedSkillSelection
}

export function extractSlashQuery(draft: string): string | null {
  if (!draft.startsWith('/')) return null
  const match = /^\/([^\s]*)$/.exec(draft)
  return match ? match[1]! : null
}

export interface BuildSlashCommandItemsParams {
  readonly hasSession: boolean
  readonly isExternalAgent: boolean
  readonly showPermission: boolean
  readonly showPlan: boolean
  readonly modelName: string
  readonly directCommands?: readonly SessionCommand[]
  readonly acpCommandNames?: readonly string[]
  readonly skills?: readonly RequestedSkillSelection[]
  readonly m: Messages
}

export function buildSlashCommandItems({
  hasSession,
  isExternalAgent,
  showPermission,
  showPlan,
  modelName,
  directCommands,
  acpCommandNames = [],
  skills = [],
  m,
}: BuildSlashCommandItemsParams): SlashCommandItem[] {
  const acpSet = new Set(
    acpCommandNames
      .map((name) => name.trim().replace(/^\/+/, '').toLowerCase())
      .filter(Boolean),
  )

  const items: SlashCommandItem[] = []

  if (hasSession && !acpSet.has('steer')) {
    items.push({
      id: 'quick:steer',
      group: 'quick',
      name: 'steer',
      label: '/steer',
      description: m.chat_queue_steerDescription(),
      insertText: '/steer ',
    })
  }

  if (hasSession && !acpSet.has('queue')) {
    items.push({
      id: 'quick:queue',
      group: 'quick',
      name: 'queue',
      label: '/queue',
      description: m.chat_queue_followUpDescription(),
      insertText: '/queue ',
    })
  }

  if (!acpSet.has('clear')) {
    items.push({
      id: 'quick:clear',
      group: 'quick',
      name: 'clear',
      label: '/clear',
      description: m.chat_slash_newDescription(),
      insertText: '/clear',
      submitImmediately: true,
    })
  }

  if (!acpSet.has('new')) {
    items.push({
      id: 'quick:new',
      group: 'quick',
      name: 'new',
      label: '/new',
      description: m.chat_slash_newDescription(),
      insertText: '/new',
      submitImmediately: true,
    })
  }

  if (!acpSet.has('help')) {
    items.push({
      id: 'quick:help',
      group: 'quick',
      name: 'help',
      label: '/help',
      description: m.chat_slash_helpDescription(),
      insertText: '/help',
      submitImmediately: true,
    })
  }

  if (!isExternalAgent && !acpSet.has('skill')) {
    items.push({
      id: 'quick:skill-list',
      group: 'quick',
      name: 'skill list',
      label: '/skill list',
      description: m.chat_slash_skillListDescription(),
      insertText: '/skill list',
      submitImmediately: true,
    })
  }

  function quick(name: string, description: string) {
    items.push({
      id: 'quick:' + name,
      group: 'quick',
      name,
      label: '/' + name,
      description,
      insertText: '/' + name,
      submitImmediately: true,
    })
  }
  if (!isExternalAgent) quick('model', m.chat_slash_modelDescription({ model: modelName }))
  if (showPermission) quick('permission', m.chat_permissionMode())
  if (showPlan) quick('plan', m.chat_planMode_commandLabel())

  const seenAgent = new Set(items.map(item => item.name))
  for (const rawName of acpCommandNames) {
    const normalized = rawName.trim().replace(/^\/+/, '')
    if (!normalized) continue
    const lower = normalized.toLowerCase()
    if (seenAgent.has(lower)) continue
    seenAgent.add(lower)
    const command = directCommands?.find((item) => item.name === normalized)
    items.push({
      id: `agent:${lower}`,
      description: command && commandDescription(command, m),
      group: command?.skill ? 'skill' : 'agent',
      name: normalized,
      label: `/${normalized}`,
      insertText: `/${normalized} `,
    })
  }

  if (!isExternalAgent) {
    const seenSkills = new Set<string>()
    for (const skill of skills) {
      const name = skill.name.trim()
      if (!name || seenSkills.has(name.toLowerCase())) continue
      seenSkills.add(name.toLowerCase())
      items.push({
        id: `skill:${name}`,
        group: 'skill',
        name,
        label: `/${name}`,
        description: skill.description?.trim() || skill.display_name?.trim() || undefined,
        insertText: '',
        skill,
      })
    }
  }

  return items
}

export function filterSlashCommandItems(
  items: readonly SlashCommandItem[],
  query: string,
): SlashCommandItem[] {
  const normalized = query.trim().toLowerCase()
  if (!normalized) return [...items]

  const prefixMatches: SlashCommandItem[] = []
  const substringMatches: SlashCommandItem[] = []

  for (const item of items) {
    const nameLower = item.name.toLowerCase()
    const descLower = (item.description ?? '').toLowerCase()
    if (nameLower.startsWith(normalized) || (item.id === 'quick:model' && normalized === 'models')) {
      prefixMatches.push(item)
    } else if (nameLower.includes(normalized) || descLower.includes(normalized)) {
      substringMatches.push(item)
    }
  }

  return [...prefixMatches, ...substringMatches]
}

export interface SlashCommandPopoverProps {
  readonly open: boolean
  readonly items: readonly SlashCommandItem[]
  readonly activeIndex: number
  readonly onActiveIndexChange: (index: number) => void
  readonly onSelect: (item: SlashCommandItem) => void
}

function GroupIcon({ group }: { readonly group: SlashCommandGroup }) {
  if (group === 'skill') {
    return <Sparkles size={13.5} strokeWidth={1.75} className="shrink-0 text-accent" aria-hidden="true" />
  }
  if (group === 'agent') {
    return <Terminal size={13.5} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
  }
  return <Zap size={13.5} strokeWidth={1.75} className="shrink-0 text-ink-3" aria-hidden="true" />
}

function resolveGroupTitle(group: SlashCommandGroup, m: Messages): string {
  switch (group) {
    case 'quick':
      return m.chat_slash_quickActions()
    case 'agent':
      return m.chat_slash_agentCommands()
    case 'skill':
      return m.chat_slash_skills()
  }
}

export function SlashCommandPopover({
  open,
  items,
  activeIndex,
  onActiveIndexChange,
  onSelect,
}: SlashCommandPopoverProps) {
  const m = useMessages()
  if (!open) return null

  const groupedOrder: SlashCommandGroup[] = []
  for (const item of items) {
    if (!groupedOrder.includes(item.group)) {
      groupedOrder.push(item.group)
    }
  }

  return (
    <div
      role="listbox"
      aria-label={m.chat_slash_quickActions()}
      onMouseDown={(event) => event.preventDefault()}
      className="absolute inset-x-0 bottom-full z-30 mb-2 overflow-hidden rounded-2xl border border-menu-border bg-raised shadow-[var(--menu-shadow)] max-md:static"
    >
      <ScrollArea className="max-h-[260px] max-md:max-h-none">
        <div className="p-1.5">
          {items.length === 0 ? (
            <div className="px-2.5 py-2 text-[12.5px] text-ink-3">{m.chat_slash_noResults()}</div>
          ) : (
            groupedOrder.map((group) => {
              const groupItems = items.filter((item) => item.group === group)
              return (
                <div key={group} className="not-first:mt-1">
                  <div className="px-2.5 py-1 text-[11px] font-medium tracking-wide text-ink-3 select-none">
                    {resolveGroupTitle(group, m)}
                  </div>
                  {groupItems.map((item) => {
                    const flatIndex = items.indexOf(item)
                    const isActive = flatIndex === activeIndex
                    return (
                      <button
                        {...touchFeedback}
                        key={item.id}
                        type="button"
                        role="option"
                        aria-selected={isActive}
                        onMouseEnter={() => onActiveIndexChange(flatIndex)}
                        onClick={() => onSelect(item)}
                        className={cn(
                          'flex w-full items-center gap-2.5 rounded-xl px-2.5 py-1.5 text-left outline-none transition-colors max-md:min-h-(--phone-hit-target)',
                          isActive ? 'bg-selected text-ink' : 'text-ink-2 hover:bg-hover-soft hover:text-ink',
                        )}
                      >
                        <GroupIcon group={item.group} />
                        <span className="shrink-0 font-mono text-[13px] font-medium text-ink">
                          {item.label}
                        </span>
                        {item.description && (
                          <span className="min-w-0 flex-1 truncate text-[12.5px] text-ink-3">
                            {item.description}
                          </span>
                        )}
                      </button>
                    )
                  })}
                </div>
              )
            })
          )}
        </div>
      </ScrollArea>
    </div>
  )
}
