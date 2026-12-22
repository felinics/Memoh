import { ConfirmDialog, selectOptionSearchText } from '@memohai/ui'
import { createContext, useContext, useState } from 'react'
import { getMessages, useMessages } from '@/infra/i18n'
import type { NativeGroup, NativePanelProps, SettingsItem } from '@/shared/settings/native-panel'
import { useSettingsPage, type Presentation } from './native-settings'

export const PresentationContext = createContext<(Presentation & { title: string }) | null>(null)

function displayItem(item: SettingsItem) {
  if (item.type === 'choice' && item.search) {
    const options = item.options.map(option => ({
      label: option.label,
      value: option.value,
      disabled: option.disabled,
      description: [option.groupLabel, option.description, option.trailing].filter(Boolean).join(', ') || undefined,
      searchText: selectOptionSearchText(option),
    }))
    return { ...item, options }
  }
  if (item.type !== 'field') return item
  // Passwords live in the form. On blur the editor forgets the plaintext and
  // offers replacement or explicit clearing, including after returning to a form.
  const secret = item.format === 'password'
  return {
    ...item, value: secret ? '' : item.value, submit: Boolean(item.onSubmit),
    filledLabel: secret && item.value ? getMessages().settings_secretFilled() : undefined,
  }
}

export function Panel({ name, pageTarget, followTail, title, onBack, groups, loading, action, footer }: NativePanelProps) {
  const host = useContext(PresentationContext)
  const m = useMessages()
  const [pending, setPending] = useState<string | null>(null)
  if (!host) throw new Error('Missing native settings presentation')
  const sections = groups.filter((g): g is NativeGroup => Boolean(g && g.items.length))
  const buttons = footer?.flatMap(button => button ? [{ ...button, type: 'action' as const }] : [])
  if (buttons?.length) sections.push({ items: buttons })
  const controls = new Map<string, Extract<SettingsItem, { id: string }>>()
  const register = (item: SettingsItem) => {
    if (!('id' in item)) return
    if (!item.id || controls.has(item.id)) throw new Error(`Duplicate or empty control on ${name}`)
    controls.set(item.id, item)
  }
  for (const section of sections) section.items.forEach(register)
  if (action) register(action)
  useSettingsPage({ ...host, onBack: onBack ?? host.onBack }, title ?? host.title, {
    type: 'panel',
    name, target: pageTarget, followTail, action, loading, handlesBack: Boolean(onBack),
    sections: sections.map(group => ({ ...group, items: group.items.map(displayItem) })),
    copied: m.common_copied(), copyFailed: m.common_copyFailed(), empty: m.common_noData(), search: m.common_search(), close: m.common_close(),
  }, (key, value) => {
    const submit = key.startsWith('submit:')
    const item = controls.get(submit ? key.slice(7) : key)
    if (!item || item.disabled) return
    if (submit) {
      if (item.type === 'field') item.onSubmit?.(value)
      return
    }
    switch (item.type) {
      case 'action':
        if (item.confirm) setPending(item.id)
        else item.run()
        break
      case 'toggle': item.onChange(value === 'true'); break
      case 'field':
      case 'dates':
      case 'tabs':
      case 'choice': item.onChange(value); break
    }
  })
  const command = pending ? controls.get(pending) : undefined
  if (command?.type !== 'action' || !command.confirm || command.disabled) return null
  return (
    <ConfirmDialog
      open
      title={command.confirm.title}
      description={command.confirm.description}
      cancelLabel={m.common_cancel()}
      confirmLabel={command.confirm.label ?? command.label}
      variant={command.tone === 'danger' ? 'danger' : 'primary'}
      onOpenChange={open => { if (!open) setPending(null) }}
      onConfirm={() => {
        setPending(null)
        command.run()
      }}
    />
  )
}
