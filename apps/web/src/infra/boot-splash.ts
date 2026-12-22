const SPLASH_VISIBLE_AFTER_MS = 200
const MARK_SETTLED_MS = 380
const SPLASH_EXIT_MS = 175

let dismissedSplash: HTMLElement | undefined

function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

export interface DismissBootSplashOptions {
  now?: () => number
  reducedMotion?: boolean
}

export function dismissBootSplash(options: DismissBootSplashOptions = {}): void {
  if (typeof document === 'undefined') return
  const splash = document.getElementById('boot-splash')
  if (!splash) return
  if (splash.classList.contains('is-failed')) return

  dismissedSplash = splash
  const now = options.now ?? (() => (typeof performance !== 'undefined' ? performance.now() : 0))
  const reducedMotion = options.reducedMotion ?? prefersReducedMotion()

  if (reducedMotion || now() < SPLASH_VISIBLE_AFTER_MS) {
    splash.remove()
    return
  }

  const docWithVT = document as Document & {
    startViewTransition?: (cb: () => void) => {
      ready: Promise<void>
      finished: Promise<void>
    }
  }

  if (typeof docWithVT.startViewTransition !== 'function') {
    splash.classList.add('is-leaving')
    window.setTimeout(() => {
      if (!splash.classList.contains('is-leaving')) return
      splash.remove()
      splash.classList.remove('is-leaving')
    }, SPLASH_EXIT_MS)
    return
  }

  const root = document.documentElement
  root.classList.add('boot-entering')
  const leave = () => {
    root.classList.remove('boot-entering')
    if (!splash.classList.contains('is-failed')) splash.remove()
  }

  try {
    const transition = docWithVT.startViewTransition(() => {
      if (!splash.classList.contains('is-failed')) splash.remove()
    })
    transition.ready.catch(() => {})
    void transition.finished.then(leave, leave)
  } catch {
    leave()
  }
}

export interface ShowBootFailureOptions {
  now?: () => number
}

export function showBootFailure(detail: string, options: ShowBootFailureOptions = {}): void {
  if (typeof document === 'undefined') return
  const splash = document.getElementById('boot-splash') ?? dismissedSplash
  if (!splash || splash.classList.contains('is-failed')) return

  splash.classList.remove('is-leaving')
  const detailEl = splash.querySelector('#boot-splash-detail')
  if (detailEl) detailEl.textContent = detail

  const now = options.now ?? (() => (typeof performance !== 'undefined' ? performance.now() : 0))
  let delay = Math.max(90, MARK_SETTLED_MS - now())

  if (!splash.isConnected) {
    document.body.append(splash)
    void splash.offsetWidth
    delay = MARK_SETTLED_MS
  }

  splash.style.setProperty('--boot-failed-delay', `${delay}ms`)
  splash.classList.add('is-failed')
}

export function resetBootSplashState(): void {
  dismissedSplash = undefined
}
