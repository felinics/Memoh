import { observeTokenChanges } from '@/data/account/token'
import { legacyUpgrade } from '@/data/edition-extensions'
import '@fontsource-variable/inter'
import './styles/misans-vf.css'
import { StrictMode } from 'react'
import {
  applyInitialFontPreferences,
  AppRootProviders,
  getOrCreateRoot,
  preloadInitialLocale,
} from '@/application/app-root-providers'
import { appRouter } from '@/application/router'
import {
  createUnauthorizedRedirectHandler,
  setupApiClient,
} from '@/data'
import { dismissBootSplash, showBootFailure } from '@/infra/boot-splash'
import { installChunkPreloadListener } from '@/infra/chunk-recovery'
import { installFileDropGuard } from '@/infra/file-drop-guard'
import { initLocale } from '@/infra/i18n'
import { installMobileNativeBridge } from '@/infra/mobile-native-bridge'
import { initSentry } from '@/infra/sentry'
import { isUnauthorizedRedirectExempt, sanitizeReturnTo, savePendingReturnTo } from '@/shared/routing/return-to'
import { initTheme } from '@/shared/theme'
import './styles.css'

initSentry()
initTheme()
let disposeBootSplash: (() => void) | undefined
function dismissInitialBootSplash() {
  const dispose = disposeBootSplash
  if (!dispose) return
  disposeBootSplash = undefined
  dispose()
  dismissBootSplash()
}
disposeBootSplash = appRouter.subscribe('onRendered', dismissInitialBootSplash)
const initialLocale = initLocale()
let disposed = false
legacyUpgrade().stage()
applyInitialFontPreferences()
const disposeFileDropGuard = installFileDropGuard()
const stopObservingToken = observeTokenChanges()
const disposeChunkPreloadListener = installChunkPreloadListener()
const disposeMobileNativeBridge = installMobileNativeBridge()
setupApiClient({
  onUnauthorized: createUnauthorizedRedirectHandler(appRouter, {
    isExempt: isUnauthorizedRedirectExempt,
    sanitize: sanitizeReturnTo,
    onBeforeRedirect: (safeReturnTo) => {
      savePendingReturnTo(safeReturnTo)
    },
  }),
})

if (import.meta.hot) {
  import.meta.hot.dispose(() => {
    disposed = true
    disposeBootSplash?.()
    disposeBootSplash = undefined
    disposeFileDropGuard()
    stopObservingToken()
    disposeChunkPreloadListener()
    disposeMobileNativeBridge()
  })
}

export function App() {
  return (
    <AppRootProviders
      router={appRouter}
      onErrorBoundaryMount={dismissInitialBootSplash}
    />
  )
}

const rootEl = document.getElementById('root')
async function mountApp() {
  if (!getComputedStyle(document.documentElement).getPropertyValue('--memoh-styles-loaded').trim()) {
    showBootFailure('Failed to load the main stylesheet')
    return
  }
  const ready = await preloadInitialLocale(initialLocale, {
    isDisposed: () => disposed,
    onFatalError: showBootFailure,
  })
  if (!ready || !rootEl) return
  getOrCreateRoot(rootEl).render(
    <StrictMode>
      <App />
    </StrictMode>,
  )
}
void mountApp()
