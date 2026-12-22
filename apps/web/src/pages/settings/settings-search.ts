import { keyboardBindings } from '@memohai/core/commands'
import type { Edition } from '@/editions'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages, SUPPORTED_LOCALES, type Messages } from '@/infra/i18n'
import { notificationTitle } from './appearance/notification-title'
import { getCommandLabel, shortcutTarget } from './appearance/shortcut-labels'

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
  edition: Edition
  addEntries?: ReturnType<Edition['useSearchOptions']>['addEntries']
  passwordLogin: boolean
  managedTitleModel: boolean
  cloudRuntime: boolean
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
  // concepts that don't occur in their labels (e.g. ASR, dark mode).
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

  const { authProvider } = ctx.edition
  const host = getBrowserHost()
  const names: Record<string, (messages: Messages) => string> = {
    providers: (t) => t.sidebar_providers(),
    supermarket: (t) => t.sidebar_supermarket(),
    runtimes: (t) => t.sidebar_runtimes(),
    account: (t) => t.settings_accountSection(),
    appearance: (t) => t.settings_appearance_title(),
    about: (t) => t.sidebar_about(),
    feedback: (t) => t.sidebar_feedback(),
  }
  const aliases: Record<string, string> = {
    supermarket: 'apps marketplace extensions plugins 应用市场 插件 商店 ストア',
    about: 'version updates 版本 更新 バージョン',
  }
  for (const section of ctx.sections) {
    const item = ctx.edition.settingsNavItems.find((entry) => entry.id === section.id)
    add(section.id, item?.getLabel ?? names[section.id] ?? (() => section.label), [], aliases[section.id])
  }
  add('providers', (t) => t.models_title(), [], 'LLM API key 模型 密钥 キー')
  add('providers', (t) => t.sidebar_voice(), ['voice'], 'audio 音频')
  add('providers', (t) => t.bots_settings_ttsModel(), 'settings.providers.capabilities.speech', 'speaking voice synthesis 语音合成 朗读 読み上げ')
  add('providers', (t) => t.bots_settings_transcriptionModel(), 'settings.providers.capabilities.transcription', 'listening speech to text voice ASR STT 语音输入 语音识别 转录 文字起こし')
  add('providers', (t) => t.sidebar_video(), ['video'], 'generation 视频生成')
  add('providers', (t) => t.sidebar_webSearch(), ['web-search'], '联网搜索')
  add('providers', (t) => t.webSearch_fetchProviders(), 'settings.providers.capabilities.fetch', 'web fetch 网页抓取')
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
  add('runtimes', (t) => t.runtimes_connect(), 'settings.runtimes.list', 'runtime pairing disconnect 配对 断开')
  if (host.localRuntime) add('runtimes', (t) => t.runtimes_thisComputer_title(), 'settings.runtimes.this-computer')

  add('account', (t) => t.settings_userProfile(), 'settings.account.profile-identity', 'avatar display name email nickname 头像 昵称 用户名 邮箱 アバター')
  add('account', (t) => t.settings_timezone(), 'settings.account.timezone', 'time zone 时区')
  if (!ctx.managedTitleModel) add('account', (t) => t.settings_titleModel(), 'settings.account.title-model', 'session title 会话标题')
  add('account', (t) => t.settings_connectedAccounts_title(), 'settings.account.connected-accounts', 'IM link binding 绑定 关联码')
  if (!authProvider.supportsPlatformAccount || ctx.passwordLogin) add('account', (t) => t.settings_changePassword(), 'settings.account.password', 'security 安全')
  if (authProvider.supportsDeviceSessions) add('account', (t) => t.settings_activeDevices(), 'settings.account.active-devices', 'devices sessions 登录设备')
  add('account', (t) => t.settings_userID(), 'settings.account.session')
  add('account', (t) => t.auth_logout(), 'settings.account.logout', 'sign out 登出 退出登录')

  add('appearance', (t) => t.settings_language(), 'settings.general.language', 'locale 中文 English 日本語')
  add('appearance', (t) => t.settings_theme(), 'settings.general.theme', 'dark light mode system 深色 浅色 暗色 夜间 ダーク ライト')
  add('appearance', notificationTitle, 'settings.general.notifications', '提醒 通知')
  add('appearance', (t) => t.settings_appearance_uiFontFamily(), 'settings.general.ui-font-family', 'typography 字体 排版')
  add('appearance', (t) => t.settings_appearance_codeFontFamily(), 'settings.general.code-font-family', 'typography monospace 等宽字体')
  if (!ctx.mobile) {
    add('appearance', (t) => t.settings_keyboard_title(), 'settings.general.keyboard', 'shortcuts hotkeys 快捷键 ショートカット')
    add('appearance', (t) => t.settings_keyboard_sendKey(), 'settings.general.send-key', 'enter keyboard shortcuts 换行 发送快捷键')
    add('appearance', (t) => t.settings_keyboard_commands_openSearch_label(), shortcutTarget('openSearch'), 'keyboard shortcuts 快捷键')
    for (const binding of keyboardBindings) {
      if (binding.hiddenInSettings) continue
      add('appearance', (t) => getCommandLabel(binding.i18nKey, t), shortcutTarget(binding.i18nKey), 'keyboard shortcuts 快捷键')
    }
  }
  add('appearance', (t) => t.settings_appearance_advanced(), 'settings.general.advanced')
  add('appearance', (t) => t.settings_appearance_showExamplesEntry(), 'settings.general.examples')
  add('appearance', (t) => t.settings_appearance_codeHighlight(), 'settings.general.highlight', 'shiki syntax 语法高亮')
  add('appearance', (t) => t.settings_appearance_mermaidTheme(), 'settings.general.mermaid', 'diagram 图表')

  ctx.addEntries?.(add, ctx.cloudRuntime)
  add('usage', (t) => t.usage_filters(), 'settings.usage.filters', 'date range bot 日期 筛选')
  add('usage', (t) => t.usage_records(), 'settings.usage.records', 'tokens consumption 明细 消耗')
  add('usage', (t) => t.usage_dailyTokens(), 'settings.usage.daily-tokens', 'daily tokens token usage 每日用量')
  add('usage', (t) => t.usage_cacheBreakdown(), 'settings.usage.cache-breakdown')
  add('usage', (t) => t.usage_cacheHitRate(), 'settings.usage.cache-hit-rate')
  add('usage', (t) => t.usage_modelDistribution(), 'settings.usage.model-distribution')

  return results.sort((a, b) => a.score - b.score)
}
