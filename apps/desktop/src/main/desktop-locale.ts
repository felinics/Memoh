import { app } from 'electron'

export type MainLocale = 'en' | 'zh' | 'ja'

export function resolveMainLocale(): MainLocale {
  let raw = ''
  try {
    if (app.isReady()) {
      raw = app.getLocale()
    }
    if (!raw && typeof app.getPreferredSystemLanguages === 'function') {
      raw = app.getPreferredSystemLanguages()[0] ?? ''
    }
  } catch {
    // Fall back to Intl when Electron locale APIs are unavailable before ready.
  }
  if (!raw) {
    try {
      raw = Intl.DateTimeFormat().resolvedOptions().locale
    } catch {
      raw = ''
    }
  }
  const locale = String(raw ?? '').trim().toLowerCase()
  if (locale.startsWith('zh')) return 'zh'
  if (locale.startsWith('ja')) return 'ja'
  return 'en'
}

export interface DesktopMenuStrings {
  showApp: string
  restartToUpdate: (version: string) => string
  bots: string
  noBots: string
  settings: string
  allSettings: string
  quitApp: string
  computerAccessLabel: string
  computerAccessOff: string
  runtimeStatus: (status: string) => string
  appSettingsMenu: string
  editMenu: string
  viewMenu: string
  windowMenu: string
  closeWindow: string
  traySettingsLabels: {
    providers: string
    runtimes: string
    supermarket: string
    usage: string
    account: string
    appearance: string
    keyboard: string
    about: string
  }
}

const RUNTIME_STATUS_MAP: Record<MainLocale, Record<string, string>> = {
  en: {
    connected: 'Connected',
    paused: 'Paused',
    connecting: 'Connecting',
    disconnected: 'Disconnected',
    error: 'Error',
    starting: 'Starting',
    stopping: 'Stopping',
  },
  zh: {
    connected: '已连接',
    paused: '已暂停',
    connecting: '连接中',
    disconnected: '未连接',
    error: '异常',
    starting: '启动中',
    stopping: '停止中',
  },
  ja: {
    connected: '接続済み',
    paused: '一時停止',
    connecting: '接続中',
    disconnected: '未接続',
    error: 'エラー',
    starting: '起動中',
    stopping: '停止中',
  },
}

const DESKTOP_MENU_STRINGS: Record<MainLocale, DesktopMenuStrings> = {
  en: {
    showApp: 'Show Memoh',
    restartToUpdate: (version) => `Restart to update${version ? ` to ${version}` : ''}`,
    bots: 'Bots',
    noBots: 'No bots',
    settings: 'Settings',
    allSettings: 'All settings',
    quitApp: 'Quit Memoh',
    computerAccessLabel: 'Computer access',
    computerAccessOff: 'Computer access: Off',
    runtimeStatus: (status) =>
      RUNTIME_STATUS_MAP.en[status] ?? (status.charAt(0).toUpperCase() + status.slice(1)),
    appSettingsMenu: 'Memoh Settings...',
    editMenu: 'Edit',
    viewMenu: 'View',
    windowMenu: 'Window',
    closeWindow: 'Close',
    traySettingsLabels: {
      providers: 'Providers',
      runtimes: 'Computers',
      supermarket: 'Supermarket',
      usage: 'Usage',
      account: 'Account',
      appearance: 'Appearance',
      keyboard: 'Keyboard shortcuts',
      about: 'About',
    },
  },
  zh: {
    showApp: '显示 Memoh',
    restartToUpdate: (version) => `重启以更新${version ? `到 ${version}` : ''}`,
    bots: 'Bot',
    noBots: '暂无 Bot',
    settings: '设置',
    allSettings: '所有设置',
    quitApp: '退出 Memoh',
    computerAccessLabel: '本机电脑接入',
    computerAccessOff: '本机电脑接入：未开启',
    runtimeStatus: (status) => RUNTIME_STATUS_MAP.zh[status] ?? status,
    appSettingsMenu: 'Memoh 设置...',
    editMenu: '编辑',
    viewMenu: '视图',
    windowMenu: '窗口',
    closeWindow: '关闭',
    traySettingsLabels: {
      providers: '服务商',
      runtimes: '电脑',
      supermarket: '应用市场',
      usage: '用量',
      account: '账户',
      appearance: '外观',
      keyboard: '快捷键',
      about: '关于',
    },
  },
  ja: {
    showApp: 'Memoh を表示',
    restartToUpdate: (version) => `${version ? `${version} に` : ''}更新して再起動`,
    bots: 'Bot',
    noBots: 'Bot なし',
    settings: '設定',
    allSettings: 'すべての設定',
    quitApp: 'Memoh を終了',
    computerAccessLabel: 'このコンピューターへのアクセス',
    computerAccessOff: 'このコンピューターへのアクセス：オフ',
    runtimeStatus: (status) => RUNTIME_STATUS_MAP.ja[status] ?? status,
    appSettingsMenu: 'Memoh 設定...',
    editMenu: '編集',
    viewMenu: '表示',
    windowMenu: 'ウインドウ',
    closeWindow: '閉じる',
    traySettingsLabels: {
      providers: 'プロバイダー',
      runtimes: 'コンピューター',
      supermarket: 'マーケットプレイス',
      usage: '使用状況',
      account: 'アカウント',
      appearance: '外観',
      keyboard: 'キーボードショートカット',
      about: 'Memoh について',
    },
  },
}

export function desktopMenuStrings(): DesktopMenuStrings {
  return DESKTOP_MENU_STRINGS[resolveMainLocale()]
}
