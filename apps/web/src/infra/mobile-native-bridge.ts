import { handleMobileBack } from './mobile-back-stack'

const HEIGHT = '--app-viewport-height'
const TOP = '--app-viewport-top'

interface MobileWindow extends Window {
  Capacitor?: {
    getPlatform?: () => string
    Plugins?: {
      PickerBack?: { setEnabled(options: { enabled: boolean }): Promise<void> }
    }
  }
  __memohImeLayout?: (wasDocked: boolean) => number[] | null
}

// Browsers that resize the layout viewport already get the right geometry from
// dvh. Safari in a browser tab can pan the visible rectangle as well.
function observeVisibleViewport(style: CSSStyleDeclaration) {
  const viewport = window.visualViewport
  if (!viewport) return
  const sync = () => {
    const scale = viewport.scale > 0 ? viewport.scale : 1
    if (!viewport.height || viewport.height * scale >= window.innerHeight - 1) {
      style.removeProperty(HEIGHT)
      style.removeProperty(TOP)
      return
    }
    style.setProperty(HEIGHT, viewport.height + 'px')
    style.setProperty(TOP, viewport.offsetTop + 'px')
  }
  sync()
  viewport.addEventListener('resize', sync)
  viewport.addEventListener('scroll', sync)
  window.addEventListener('resize', sync)
  return () => {
    viewport.removeEventListener('resize', sync)
    viewport.removeEventListener('scroll', sync)
    window.removeEventListener('resize', sync)
  }
}

// A field can already have focus when a smaller viewport cuts it off.
// Check after layout so the browser can scroll only the necessary distance.
function observeFieldVisibility() {
  const root = document.getElementById('root')
  if (!root) return
  const touch = window.matchMedia('(pointer: coarse)')
  let height = 0
  const observer = new ResizeObserver(([entry]) => {
    const shrinking = entry.contentRect.height < height
    height = entry.contentRect.height
    if (!shrinking || !touch.matches) return
    const field = document.activeElement
    if (!field?.matches(':read-write') || field.closest('[data-ime-dock]')) return
    field.scrollIntoView({ block: 'nearest', inline: 'nearest', behavior: 'instant' })
  })
  observer.observe(root)
  return () => observer.disconnect()
}

// Forms and searches reflow in the system viewport. Only a visible bottom
// editor needs a separate drawing region while the viewport is changing.
function measureImeLayout(dock: Element | null) {
  const layout = dock?.closest<HTMLElement>('[data-ime-layout]')
  if (!layout || !dock?.getClientRects().length || dock.closest('[inert], [aria-hidden="true"]')) return null
  const top = layout.querySelector('[data-ime-fixed]')?.getBoundingClientRect().bottom ?? 0
  const bottom = layout.dataset.imeLayout === 'center'
    ? layout.getBoundingClientRect().bottom - dock.getBoundingClientRect().top
    : 0
  return [top, bottom].map(value => Math.round(value * window.devicePixelRatio))
}

// Keep ordinary search fields and nested forms on Android's normal Back
// order. Only a menu above the still-focused draft should precede the IME.
export function bindPickerBack() {
  const plugin = (window as MobileWindow).Capacitor?.Plugins?.PickerBack
  if (!plugin) return
  const setEnabled = (enabled: boolean) => {
    void plugin.setEnabled({ enabled }).catch((error: unknown) => console.warn('Picker back unavailable', error))
  }
  const sync = () => setEnabled(Boolean(document.activeElement?.matches('[data-composer-card] textarea')))
  sync()
  document.addEventListener('focusin', sync)
  return () => {
    document.removeEventListener('focusin', sync)
    setEnabled(false)
  }
}

function installAndroid(host: MobileWindow) {
  // A blank tap blurs before the IME starts closing. Only reuse the editor
  // that opened it, never another chat underneath the foreground page.
  let lastDock: WeakRef<Element> | undefined
  host.__memohImeLayout = (wasDocked) => {
    const focus = document.activeElement
    const dock = wasDocked && focus === document.body
      ? lastDock?.deref()
      : focus?.closest('[data-ime-dock]')
    lastDock = dock ? new WeakRef(dock) : undefined
    return measureImeLayout(dock ?? null)
  }
  const back = import('@capacitor/app')
    .then(({ App }) => App.addListener('backButton', () => {
      if (handleMobileBack() === 'exit') void App.minimizeApp()
    }))
    .catch((error: unknown) => console.warn('Native back unavailable', error))
  return () => {
    delete host.__memohImeLayout
    void back.then(listener => listener?.remove())
  }
}

// WKWebView may report sticky activation before the first touch. Only an
// actual interaction in this document should suppress cold-launch autofocus.
let iosInteracted: boolean | undefined

export function hasMobileInteraction() {
  return iosInteracted ?? navigator.userActivation?.hasBeenActive
}

export function installMobileNativeBridge(): () => void {
  const host = window as MobileWindow
  const style = document.documentElement.style
  const disposeFields = observeFieldVisibility()
  const platform = host.Capacitor?.getPlatform?.()
  // The iOS shell constrains the WebView to UIKeyboardLayoutGuide. Applying
  // visualViewport offsets again would pan or shrink an already resized page.
  let dispose: (() => void) | undefined
  if (platform === 'android') dispose = installAndroid(host)
  else if (platform === 'ios') {
    document.documentElement.dataset.nativePlatform = platform
    iosInteracted = false
    const record = () => { iosInteracted = true }
    host.addEventListener('pointerdown', record, { capture: true, once: true })
    host.addEventListener('keydown', record, { capture: true, once: true })
    dispose = () => {
      host.removeEventListener('pointerdown', record, true)
      host.removeEventListener('keydown', record, true)
      iosInteracted = undefined
      delete document.documentElement.dataset.nativePlatform
    }
  } else dispose = observeVisibleViewport(style)

  return () => {
    disposeFields?.()
    dispose?.()
    style.removeProperty(HEIGHT)
    style.removeProperty(TOP)
  }
}
