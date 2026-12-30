// Desktop renderer entry. Owns Electron HostBridge construction and mounts the
// Memoh 1.5 React web app via `@memohai/web/desktop-entry`. Pairs with
// `src/renderer/index.html`.

import './desktop-shell.css'
import { hasPendingDesktopChanges, mountDesktopWebApp } from '@memohai/web/desktop-entry'
import { ConnectServer } from './connect/ConnectServer'
import { isCurrentServerProbe } from './connect/connection-navigation'
import { createDesktopHostBridge } from './desktop-host-bridge'
import { NotFound } from './not-found/NotFound'
import { isRendererNavigationTarget } from './renderer-navigation'

function renderMissingDesktopBridgeHint(container: HTMLElement): void {
  const wrapper = document.createElement('main')
  wrapper.className = 'grid min-h-dvh place-items-center bg-page p-6 text-center text-ink'

  const card = document.createElement('div')
  card.className = 'flex max-w-sm flex-col items-center gap-2 rounded-2xl border border-card-border bg-surface px-6 py-5'

  const title = document.createElement('h1')
  title.className = 'text-[15px] font-medium text-ink'
  title.textContent = 'Memoh Desktop'

  const body = document.createElement('p')
  body.className = 'text-[13px] leading-relaxed text-ink-2'
  body.textContent = 'This entry requires the Memoh Desktop Electron shell. Open it inside the Desktop app window rather than a browser tab.'

  card.append(title, body)
  wrapper.append(card)
  container.replaceChildren(wrapper)
}

async function bootstrap(): Promise<void> {
  const container = document.getElementById('root')
  if (!container) return

  const desktopApi = (window as { api?: typeof window.api }).api
  if (!desktopApi?.desktop) {
    renderMissingDesktopBridgeHint(container)
    return
  }

  desktopApi.desktop.onCheckPendingChanges(hasPendingDesktopChanges)
  const initialStatus = await desktopApi.desktop.getServerStatus()
  const host = createDesktopHostBridge({ serverStatus: initialStatus })
  const unconfiguredServer = !initialStatus.managed && !initialStatus.baseUrl.trim()

  const { router } = mountDesktopWebApp(container, {
    host,
    initialPath: unconfiguredServer ? '/connect' : undefined,
    connectComponent: ConnectServer,
    notFoundComponent: NotFound,
    isNavigationTargetAllowed: isRendererNavigationTarget,
  })

  if (!initialStatus.managed && !unconfiguredServer && host.serverConnection) {
    void host.serverConnection
      .probe()
      .then(async (probeResult) => {
        if (probeResult.ok) return
        const latestStatus = await host.serverConnection?.getStatus()
        if (!latestStatus || !isCurrentServerProbe(probeResult.baseUrl, latestStatus.baseUrl)) {
          return
        }
        const currentPath = router.state.location.pathname
        if (currentPath === '/connect' || currentPath === '/not-found') return
        const returnTo = `${currentPath}${router.state.location.searchStr}${router.state.location.hash}`
        const target = returnTo && returnTo !== '/'
          ? `/connect?return_to=${encodeURIComponent(returnTo)}`
          : '/connect'
        await router.navigate({ href: target, replace: true })
      })
      .catch(() => {})
  }
}

void bootstrap()
