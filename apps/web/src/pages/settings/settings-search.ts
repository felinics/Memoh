import { keyboardBindings } from '@memohai/core/commands'
import { getMessages, SUPPORTED_LOCALES, type Messages } from '@/infra/i18n'
import { notificationTitle } from './appearance/notification-title'
import { getCommandLabel, isSupportedShortcut, shortcutTarget } from './appearance/shortcut-labels'
import keywords from './settings-search-keywords.json'

export interface SearchSection {
  id: string
  label: string
}

export interface SearchResult {
  section: SearchSection
  label: string
  target?: string
  subpath?: readonly string[]
}

interface SearchContext {
  mobile: boolean
  sections: readonly SearchSection[]
  providers: readonly { id?: string; name?: string }[]
  models: readonly { provider_id?: string; model_id?: string; name?: string }[]
}

function normalize(text: string) {
  return text.normalize('NFKC').toLowerCase().replace(/[\s_./-]+/g, '')
}

export function searchSettings(query: string, m: Messages, ctx: SearchContext): SearchResult[] {
  const terms = query.trim().split(/\s+/).map(normalize).filter(Boolean)
  if (!terms.length) return []
  const results: (SearchResult & { score: number })[] = []
  const sections = new Map(ctx.sections.map((section) => [section.id, section]))
  const locales = SUPPORTED_LOCALES.map((locale) => getMessages(locale))

  // Index the same translations the controls render. Aliases cover common
  // concepts that don't occur in their labels (e.g. dark mode).
  function add(
    id: string,
    label: (messages: Messages) => string,
    destination: string | readonly string[] = [],
    aliases = '',
  ) {
    const section = sections.get(id)
    if (!section) return
    const titles = locales.map((messages) => normalize(label(messages)))
    const context = [section.label, id, ...aliases.split(/\s+/)].map(normalize)
    const fields = [...titles, ...context]
    if (!terms.every((term) => fields.some((field) => field.includes(term)))) return
    const exact = titles.includes(terms.join(''))
    const score = exact ? 0 : terms.every((term) => titles.some((title) => title.includes(term))) ? 1 : 2
    results.push({
      section, label: label(m), score,
      ...(typeof destination === 'string' ? { target: destination } : { subpath: destination }),
    })
  }

  add('about', (t) => t.sidebar_about(), [], keywords.about)
  add('appearance', (t) => t.settings_appearance_title())
  add('providers', (t) => t.models_title(), [], keywords.providers)
  add('workspaces', (t) => t.settings_workspaces_title(), [], keywords.workspaces)
  const modelsByProvider = new Map<string, string[]>()
  for (const model of ctx.models) {
    if (!model.provider_id) continue
    const names = modelsByProvider.get(model.provider_id) ?? []
    names.push([model.name, model.model_id].join(' '))
    modelsByProvider.set(model.provider_id, names)
  }
  for (const provider of ctx.providers) {
    if (!provider.id || !provider.name) continue
    const name = provider.name
    add('providers', () => name, ['models', provider.id], modelsByProvider.get(provider.id)?.join(' '))
  }

  add('appearance', (t) => t.settings_language(), 'settings.general.language', keywords.language)
  add('appearance', (t) => t.settings_theme(), 'settings.general.theme', keywords.theme)
  add('appearance', notificationTitle, 'settings.general.notifications', keywords.notifications)
  add('appearance', (t) => t.settings_appearance_uiFontFamily(), 'settings.general.ui-font-family', keywords.uiFontFamily)
  add('appearance', (t) => t.settings_appearance_codeFontFamily(), 'settings.general.code-font-family', keywords.codeFontFamily)
  if (!ctx.mobile) {
    add('appearance', (t) => t.settings_keyboard_title(), 'settings.general.keyboard', keywords.keyboard)
    add('appearance', (t) => t.settings_keyboard_sendKey(), 'settings.general.send-key', keywords.sendKey)
    add('appearance', (t) => t.settings_keyboard_commands_openSearch_label(), shortcutTarget('openSearch'), keywords.shortcut)
    for (const binding of keyboardBindings) {
      if (binding.hiddenInSettings || !isSupportedShortcut(binding.i18nKey)) continue
      add('appearance', (t) => getCommandLabel(binding.i18nKey, t), shortcutTarget(binding.i18nKey), keywords.shortcut)
    }
  }
  add('appearance', (t) => t.settings_appearance_advanced(), 'settings.general.advanced')
  add('appearance', (t) => t.settings_appearance_codeHighlight(), 'settings.general.highlight', keywords.highlight)
  add('appearance', (t) => t.settings_appearance_mermaidTheme(), 'settings.general.mermaid', keywords.mermaid)

  return results.sort((a, b) => a.score - b.score)
}
