import { WebContentsView, type BrowserWindow, type Rectangle } from 'electron'

function isLoopbackHostname(hostname: string): boolean {
  const stripped = hostname.trim().replace(/^\[|\]$/g, '').toLowerCase()
  return stripped === 'localhost'
    || stripped === '::1'
    || stripped === '0:0:0:0:0:0:0:1'
    || /^127(?:\.\d{1,3}){3}$/.test(stripped)
}

function normalizePreviewHostname(hostname: string): string {
  const stripped = hostname.trim().replace(/^\[|\]$/g, '').toLowerCase()
  return isLoopbackHostname(stripped) ? 'localhost' : stripped
}

function matchPreviewBase(baseUrl: string, url: URL): { launch: string; preview: string } | null {
  let base: URL
  try {
    base = new URL(baseUrl)
  } catch {
    return null
  }
  const prefix = base.pathname.replace(/\/$/, '') + '/api/v1/browser-sessions/'
  const suffix = url.pathname.slice(prefix.length)
  const sameOriginOrLoopback = url.origin === base.origin
    || (url.protocol === base.protocol && url.port === base.port
      && isLoopbackHostname(url.hostname) && isLoopbackHostname(base.hostname))
  if (!['https:', 'http:'].includes(base.protocol) || !sameOriginOrLoopback
    || url.username || url.password || url.search || url.hash
    || !url.pathname.startsWith(prefix) || !/^[a-f0-9]{32}\/launch$/.test(suffix)) {
    return null
  }
  const previewHost = `${suffix.slice(0, 32)}.browser.${normalizePreviewHostname(base.hostname)}`
  const preview = new URL(`${base.protocol}//${previewHost}${base.port ? `:${base.port}` : ''}`)
  return { launch: url.href, preview: preview.origin }
}

export function previewOrigins(
  baseUrl: string,
  raw: unknown,
  extraBaseUrls: readonly string[] = [],
): { launch: string; preview: string } {
  if (typeof raw !== 'string') throw new Error('invalid browser preview URL')
  const url = new URL(raw)
  for (const candidate of [baseUrl, ...extraBaseUrls]) {
    if (!candidate) continue
    const matched = matchPreviewBase(candidate, url)
    if (matched) return matched
  }
  throw new Error('browser preview URL outside configured deployment')
}

export function previewBounds(raw: unknown, size: number[], zoom: number): Rectangle | null {
  if (raw === null) return null
  if (!raw || typeof raw !== 'object') throw new Error('invalid browser preview bounds')
  const b = raw as Rectangle
  if (![b.x, b.y, b.width, b.height].every(Number.isFinite) || b.width < 0 || b.height < 0) {
    throw new Error('invalid browser preview bounds')
  }
  const x = Math.max(0, Math.min(size[0], Math.round(b.x * zoom)))
  const y = Math.max(0, Math.min(size[1], Math.round(b.y * zoom)))
  const right = Math.max(x, Math.min(size[0], Math.round((b.x + b.width) * zoom)))
  const bottom = Math.max(y, Math.min(size[1], Math.round((b.y + b.height) * zoom)))
  return right > x && bottom > y ? { x, y, width: right - x, height: bottom - y } : null
}

// A native child view occupies the existing pane but owns a top-level document.
// Its HTTPS launch receives the host-only Lax login cookie; the subsequent
// preview receives its Strict cookie without weakening the shared cookie jar.
// Untrusted preview content has neither the app preload nor a Node bridge.
export class DesktopBrowserPreviews {
  private readonly views = new Map<string, { view: WebContentsView; owner: BrowserWindow; launch: string; bounds: Rectangle | null }>()
  private readonly owners = new WeakSet<BrowserWindow>()
  private readonly suspension = new WeakMap<BrowserWindow, { paused: boolean; revision: number; captures: Map<string, Promise<string>> }>()

  async open(
    owner: BrowserWindow,
    baseUrl: string,
    id: string,
    rawUrl: unknown,
    extraBaseUrls: readonly string[] = [],
  ): Promise<void> {
    if (typeof id !== 'string' || !id || id.length > 128) throw new Error('invalid browser preview ID')
    const origins = previewOrigins(baseUrl, rawUrl, extraBaseUrls)
    this.close(id)
    if (this.views.size >= 16) throw new Error('too many browser previews')
    const view = new WebContentsView({ webPreferences: {
      session: owner.webContents.session, sandbox: true, contextIsolation: true, nodeIntegration: false,
    } })
    const entry = { view, owner, launch: origins.launch, bounds: null as Rectangle | null }
    this.views.set(id, entry)
    owner.contentView.addChildView(view)
    view.setVisible(false)
    const allowed = (raw: string): boolean => {
      try {
        const url = new URL(raw)
        return !url.username && !url.password && (url.href === origins.launch || url.origin === origins.preview)
      } catch { return false }
    }
    view.webContents.setWindowOpenHandler(() => ({ action: 'deny' }))
    view.webContents.on('will-attach-webview', event => event.preventDefault())
    view.webContents.on('will-navigate', (event, url) => { if (!allowed(url)) event.preventDefault() })
    view.webContents.on('will-redirect', (event, url, _inPlace, isMainFrame) => {
      if (isMainFrame && !allowed(url)) event.preventDefault()
    })
    if (!this.owners.has(owner)) {
      this.owners.add(owner)
      owner.on('closed', () => this.closeOwner(owner))
      owner.webContents.on('did-start-navigation', (_event, _url, inPlace, isMainFrame) => {
        if (isMainFrame && !inPlace) this.closeOwner(owner)
      })
    }
    try { await view.webContents.loadURL(origins.launch) } catch (error) {
      if (this.views.get(id) !== entry) return // superseded or pane closed during navigation
      this.close(id)
      throw error
    }
  }

  layout(owner: BrowserWindow, id: string, raw: unknown): void {
    const entry = this.views.get(id)
    if (!entry || entry.owner !== owner) return
    const bounds = previewBounds(raw, owner.getContentSize(), owner.webContents.getZoomFactor())
    entry.bounds = bounds
    if (bounds) entry.view.setBounds(bounds)
    entry.view.setVisible(bounds !== null && !this.suspension.get(owner)?.paused)
  }

  suspend(owner: BrowserWindow, paused: boolean): { revision: number; ids: string[] } {
    const previous = this.suspension.get(owner)
    if (paused && previous?.paused) return { revision: previous.revision, ids: [...previous.captures.keys()] }
    const revision = (previous?.revision ?? 0) + 1
    const captures = new Map<string, Promise<string>>()
    const state = { paused, revision, captures }
    this.suspension.set(owner, state)
    for (const [id, entry] of this.views) {
      if (entry.owner !== owner) continue
      if (paused && entry.view.getVisible()) {
        const capture = entry.view.webContents.capturePage().then(frame => {
          if (this.suspension.get(owner) !== state || entry.view.webContents.isDestroyed() || frame.isEmpty()) return ''
          const size = frame.getSize()
          const scale = Math.min(1, 1600 / Math.max(size.width, size.height))
          return scale < 1
            ? frame.resize({ width: Math.round(size.width * scale) }).toDataURL()
            : frame.toDataURL()
        }).catch(() => '')
        captures.set(id, capture)
      }
      const hadFocus = entry.view.webContents.isFocused()
      entry.view.setVisible(!paused && entry.bounds !== null)
      if (paused && hadFocus && !owner.isDestroyed()) owner.webContents.focus()
    }
    return { revision, ids: [...captures.keys()] }
  }

  async snapshot(owner: BrowserWindow, revision: number, id: string): Promise<string> {
    const state = this.suspension.get(owner)
    const entry = this.views.get(id)
    if (!state?.paused || state.revision !== revision || entry?.owner !== owner) return ''
    const frame = await state.captures.get(id)
    return frame && this.suspension.get(owner) === state && this.views.get(id) === entry ? frame : ''
  }

  close(id: string): void {
    const entry = this.views.get(id)
    if (!entry) return
    this.views.delete(id)
    this.suspension.get(entry.owner)?.captures.delete(id)
    if (!entry.owner.isDestroyed()) entry.owner.contentView.removeChildView(entry.view)
    if (!entry.view.webContents.isDestroyed()) entry.view.webContents.close()
  }

  private closeOwner(owner: BrowserWindow): void {
    for (const [id, entry] of this.views) if (entry.owner === owner) this.close(id)
    this.suspension.delete(owner)
  }
}
