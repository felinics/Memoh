import type { DateRangePreset, DateRangeValue } from '@memohai/ui'
import { createContext, createElement, useContext, useLayoutEffect, type ComponentType } from 'react'
import { getActiveLocale, getMessages, useMessages } from '@/infra/i18n'
import {
  form,
  type ChoiceField,
  type ControlProps,
  type RowBase,
  type SettingsAction,
  type SettingsOption,
  type TextField,
  type ToggleField,
} from './form'

export type { SettingsOption } from './form'

interface Input extends Omit<TextField, 'format'> {
  format?: TextField['format'] | 'search' | 'multiline' | 'number' | 'integer'
  onSubmit?: (text: string) => void
}

interface Options extends Omit<ChoiceField, 'type'> {
  type: 'choice' | 'tabs'
}

interface Copy extends RowBase {
  type: 'copy'
  inlineAction?: boolean
  value: string
}

interface Illustration extends RowBase {
  type: 'image'
  data: string
  size?: number
}

interface DateSelection extends RowBase {
  type: 'dates'
  id: string
  locale: string
  start?: number
  end?: number
  value?: string
  presets: { label: string; start: number; end: number }[]
  confirm: string
  from: string
  to: string
  clearable: boolean
  onChange: (value: string) => void
}

interface Chart {
  type: 'chart'
  kind: 'pie' | 'bar' | 'line'
  categories: readonly string[]
  series: readonly { name: string; data: readonly number[] }[]
  percent?: boolean
  label: string
  previous: string
  next: string
}

interface Info extends RowBase {
  type: 'info'
  value?: string
  progress?: number
}

export type SettingsItem = SettingsAction | Input | Options | ToggleField | Info | Copy | Illustration | DateSelection | Chart
export interface NativeGroup {
  title?: string
  target?: string
  items: readonly SettingsItem[]
}
type Optional<T> = T | false | null | undefined

export interface NativePanelProps {
  name: string
  /** Last entry to reveal on open or while the reader stays at the end. */
  followTail?: string
  pageTarget?: string
  title?: string
  onBack?: () => void
  groups: readonly Optional<NativeGroup>[]
  loading?: boolean
  action?: SettingsAction
  /** Form actions are bound only after a row is tapped. */
  footer?: readonly Optional<Omit<SettingsAction, 'type'>>[]
}

// Declarative settings fields share the same callbacks as the browser controls.
// Identifiers are scoped to a page and must survive filtering and reordering.
export const settings = {
  group(title: string | undefined, ...items: Optional<SettingsItem>[]): NativeGroup {
    return { title, items: items.filter((item): item is SettingsItem => Boolean(item)) }
  },
  chart(kind: Chart['kind'], label: string, categories: Chart['categories'], series: Chart['series'], percent = false): Chart {
    const m = getMessages()
    return { type: 'chart', kind, label, categories, series, percent,
      previous: m.usage_previousPoint(), next: m.usage_nextPoint() }
  },
  dates(id: string, label: string, value: DateRangeValue | undefined, presets: readonly DateRangePreset[],
    onChange: (dates: DateRangeValue | undefined) => void, clearable = false): DateSelection {
    // Material date pickers exchange UTC midnights. Preserve the calendar days;
    // each query decides separately how to convert them to a reporting interval.
    return {
      type: 'dates', id, label, clearable, locale: getActiveLocale(), confirm: getMessages().common_confirm(),
      from: getMessages().usage_dateFrom(), to: getMessages().usage_dateTo(),
      start: value?.start ? Date.parse(value.start) : undefined,
      end: value?.end ? Date.parse(value.end) : undefined,
      value: value?.start ? [value.start, value.end].filter(Boolean).join(' – ') : undefined,
      presets: presets.flatMap(({ label, range }) => range.start && range.end
        ? [{ label, start: Date.parse(range.start), end: Date.parse(range.end) }] : []),
      onChange(selection) {
        if (clearable && selection === '') return onChange(undefined)
        const [start, end] = selection.split('/').map(Number)
        if (Number.isFinite(new Date(start).getTime()) && Number.isFinite(new Date(end).getTime())) {
          onChange({ start: new Date(start).toISOString().slice(0, 10), end: new Date(end).toISOString().slice(0, 10) })
        }
      },
    }
  },
  image(label: string, data: string, size?: number): Illustration {
    return { type: 'image', label, data, size }
  },
  message(value: string): Copy {
    return { type: 'copy', label: getMessages().common_copy(), value, inlineAction: true }
  },
  copy(label: string, value: string, description?: string): Copy {
    return { type: 'copy', label, value, description }
  },
  info(label: string, description?: string, extra?: Omit<Info, 'type' | 'label' | 'description'>): Info {
    return { type: 'info', label, description, ...extra }
  },
  action: form.action,
  field(id: string, label: string, value: string, onChange: Input['onChange'], extra?: ControlProps<Input>): Input {
    return { ...form.field(id, label, value, onChange), ...extra }
  },
  integer(id: string, label: string, value: number | null | undefined,
    onChange: (value: number | null) => void, extra?: ControlProps<Input>): Input {
    return {
      type: 'field', id, label, value: value == null ? '' : String(value), ...extra, format: 'integer',
      onChange(text) {
        if (!text) onChange(null)
        else if (/^\d+$/.test(text) && Number.isSafeInteger(Number(text))) onChange(Number(text))
      },
    }
  },
  toggle: form.toggle,
  choice<T extends string>(
    id: string, label: string, value: string, options: readonly (SettingsOption & { value: T })[],
    onChange: (value: T) => void, extra?: ControlProps<Options> & { tabs?: boolean },
  ): Options {
    const { tabs, ...rest } = extra ?? {}
    return { ...form.choice(id, label, value, options, onChange, rest), type: tabs ? 'tabs' : 'choice' }
  },
}

// The active settings host supplies the renderer so edition-specific pages
// can keep their own hooks without depending on the settings application shell.
export const NativePanelContext = createContext<{
  renderer: ComponentType<NativePanelProps>
  section: string
} | null>(null)

// Embedded checkout fields must stay in the document that owns the SDK.
export const SettingsWebContent = createContext<((shown: boolean) => void) | null>(null)

export function useSettingsWebContent() {
  const show = useContext(SettingsWebContent)
  useLayoutEffect(() => {
    if (!show) return
    show(true)
    return () => show(false)
  }, [show])
}

export function useNativePanel() {
  return useContext(NativePanelContext) !== null
}

export function NativePanelError({ retry, reload, onBack, disabled }: {
  retry: () => void
  reload?: () => void
  onBack?: () => void
  disabled?: boolean
}) {
  const m = useMessages()
  return createElement(NativeSectionPanel, {
    onBack,
    groups: [settings.group(undefined,
      settings.info(m.common_somethingWentWrong()),
      settings.action('retry', m.common_retry(), retry, { disabled }),
      reload && settings.action('reload', m.common_reloadPage(), reload))],
  })
}

function usePanelHost() {
  const host = useContext(NativePanelContext)
  if (!host) throw new Error('Native settings require a presentation host')
  return host
}

// Loading and retry are states of the requested section. Native navigation
// uses the name as its history key, including before the module has loaded.
export function NativeSectionPanel(props: Omit<NativePanelProps, 'name'>) {
  const { renderer, section } = usePanelHost()
  return createElement(renderer, { ...props, name: section })
}

export function NativePanel(props: NativePanelProps) {
  return createElement(usePanelHost().renderer, props)
}
