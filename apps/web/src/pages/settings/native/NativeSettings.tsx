import { useCallback, useEffect, useEffectEvent, useId, useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { useSonner } from 'sonner'
import { fontFamilyNames } from '@/data'
import type { Edition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { NativePanelContext, SettingsWebContent } from '@/shared/settings/native-panel'
import { useMermaidPreview } from '../appearance/appearance-previews'
import { useAdvancedAppearance } from '../appearance/useAdvancedAppearance'
import { useAppearance } from '../appearance/useAppearance'
import { useSettingsSearch } from '../SettingsSearch'
import type { SearchResult, SearchSection } from '../settings-search'
import { useSettingsPage, useSettingsWindow, type NativePage, type Presentation } from './native-settings'
import { useCodePreview, useDiagramImage } from './previews'
import { Panel, PresentationContext } from './Panel'

interface Props extends Omit<Presentation, 'session'> {
  page: NativePage | null
  section: string
  supportOpen: boolean
  supportDialog?: ReactNode
  title: string
  edition: Edition
  groups: readonly { items: readonly SearchSection[] }[]
  onSelect: (result: SearchResult) => void
  onAdvanced: () => void
  children: ReactNode
}

export function NativeSettings(props: Props) {
  const [query, setQuery] = useState('')
  const session = useId()
  const active = props.page !== null || props.supportOpen
  const [web, setWeb] = useState<'shown' | 'returning' | null>(null)
  const showWeb = useCallback((shown: boolean) => setWeb(shown ? 'shown' : 'returning'), [])
  const { plugin } = props
  const fallback = useEffectEvent(props.fallback)
  useSettingsWindow(plugin, session, active, () => {
    if (web === 'returning') setWeb(null)
  })
  useEffect(() => {
    if (!active || web !== 'shown') return
    void plugin.dismiss({ session, afterWebPaint: true }).catch(fallback)
  }, [active, plugin, session, web])
  if (!active && web) setWeb(null)
  if (!active && query) setQuery('')
  const presentation = { plugin: props.plugin, session, onBack: props.onBack, fallback: props.fallback }
  // The feedback slot owns unsent drafts across settings visits.
  return (
    <PresentationContext value={{ ...presentation, title: props.title }}>
      {active && <SettingsNotifications plugin={props.plugin} />}
      <NativePanelContext value={props.supportOpen ? { renderer: Panel, section: 'feedback' } : null}>
        {props.supportDialog}
      </NativePanelContext>
      {!props.supportOpen && (
        <NativePanelContext value={{ renderer: Panel, section: props.section }}>
          {active && web && createPortal(<div aria-hidden className="fixed inset-0 z-40 bg-page" />, document.body)}
          {props.page === 'panel' && (
            <SettingsWebContent value={showWeb}>{props.children}</SettingsWebContent>
          )}
          {props.page === 'index' && <IndexPage {...props} {...presentation} query={query} setQuery={setQuery} />}
          {props.page === 'appearance' && <AppearancePage {...presentation} onAdvanced={props.onAdvanced} />}
          {props.page === 'advanced' && <AdvancedPage {...presentation} />}
        </NativePanelContext>
      )}
    </PresentationContext>
  )
}

function SettingsNotifications({ plugin }: Pick<Presentation, 'plugin'>) {
  const { toasts } = useSonner()
  const [displayed] = useState(() => new Map<string | number, string>())
  useEffect(() => {
    for (const item of toasts) {
      if (item.type === 'loading' || typeof item.title !== 'string') continue
      const message = typeof item.description === 'string' ? [item.title, item.description].join('\n') : item.title
      if (displayed.get(item.id) === message) continue
      displayed.set(item.id, message)
      void plugin.showMessage({ message }).catch(console.error)
    }
  }, [displayed, plugin, toasts])
  return null
}

function IndexPage(props: Props & Presentation & { query: string; setQuery: (value: string) => void }) {
  const m = useMessages()
  const groups = props.groups.map(group => group.items.map(({ id, label }) => ({ id, label })))
  const sections = groups.flat()
  const results = useSettingsSearch(props.edition, sections, props.query)
  // The result order can change when provider or permission queries finish.
  const choices = results.map(({ section, target, label, subpath }) => ({
    id: JSON.stringify([section.id, target, subpath, label]),
    label,
    subtitle: label === section.label ? undefined : section.label,
  }))
  useSettingsPage(props, m.sidebar_settings(), {
    type: 'index',
    groups,
    query: props.query,
    results: choices,
    placeholder: m.settings_searchPlaceholder(),
    empty: m.settings_searchEmpty(),
  }, (action, value) => {
    switch (action) {
      case 'query': return props.setQuery(value)
      case 'section': {
        const section = sections.find(item => item.id === value)
        if (section) props.onSelect({ section, label: section.label })
        return
      }
      case 'result': {
        const result = results[choices.findIndex(item => item.id === value)]
        if (result) props.onSelect(result)
      }
    }
  })
  return null
}

function choose<T extends string>(field: {
  options: readonly { value: T }[]
  onValueChange: (value: T) => void
}, raw: string) {
  const option = field.options.find(item => item.value === raw)
  if (option) field.onValueChange(option.value)
}

function AppearancePage(props: Presentation & { onAdvanced: () => void }) {
  const m = useMessages()
  const fields = useAppearance((error, fallback, options) => {
    const view = formatLocalizedApiError(error, fallback, options)
    if (view.message) {
      void props.plugin.showMessage({ message: view.message }).catch(() => toastApiError(error, fallback, options))
    }
    return view
  })
  useSettingsPage(props, m.settings_appearance_title(), {
    type: 'appearance',
    ...fields,
    interfaceTitle: m.settings_appearance_interface(),
    typography: m.settings_appearance_typography(),
    reset: m.settings_keyboard_row_reset(),
    advanced: m.settings_appearance_advanced(),
  }, (action, value) => {
    switch (action) {
      case 'advanced': return props.onAdvanced()
      case 'language': return choose(fields.language, value)
      case 'theme': return choose(fields.theme, value)
      case 'uiFont': return fields.uiFont.commit(value)
      case 'codeFont': return fields.codeFont.commit(value)
      case 'notifications':
        if (!fields.notifications.disabled) void fields.notifications.onCheckedChange(value === 'true')
    }
  })
  return null
}

function AdvancedPage(props: Presentation) {
  const m = useMessages()
  const { examples, light, dark, mermaid, resolvedMermaidTheme, previewFontFamily } = useAdvancedAppearance()
  const lightPreview = useCodePreview(light.value)
  const darkPreview = useCodePreview(dark.value)
  const svg = useMermaidPreview(mermaid.value, resolvedMermaidTheme)
  const diagram = useDiagramImage(svg)
  useSettingsPage(props, m.settings_appearance_advanced(), {
    type: 'advanced',
    examples, light, dark, mermaid, lightPreview, darkPreview, diagram,
    codeFonts: fontFamilyNames(previewFontFamily),
    close: m.common_close(),
    diagramDark: resolvedMermaidTheme === 'dark',
    error: diagram === null ? m.common_loadFailed() : undefined,
    highlight: m.settings_appearance_codeHighlight(),
    placeholder: m.settings_appearance_shikiThemeSearch(),
    empty: m.settings_appearance_shikiThemeEmpty(),
  }, (action, value) => {
    switch (action) {
      case 'examples': return examples.onCheckedChange(value === 'true')
      case 'light': return choose(light, value)
      case 'dark': return choose(dark, value)
      case 'mermaid': return choose(mermaid, value)
    }
  })
  return null
}
