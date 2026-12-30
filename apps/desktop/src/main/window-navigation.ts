export const RENDERER_NAVIGATE_CHANNEL = 'renderer:navigate'
export const RENDERER_NAVIGATION_READY_CHANNEL = 'renderer:navigation-ready'

interface NavigationWindow {
  isDestroyed(): boolean
  webContents: {
    isLoading(): boolean
    send(channel: string, target: string): void
  }
}

interface RendererLoadWindow {
  isDestroyed(): boolean
  webContents: {
    once(event: 'did-finish-load', listener: () => void): void
  }
}

export interface RendererNavigationQueue {
  track(window: NavigationWindow): void
  markNotReady(window: NavigationWindow): void
  markReady(window: NavigationWindow): void
  clear(window: NavigationWindow): void
  dispatch(window: NavigationWindow, target: string): void
}

// Tracks explicit renderer readiness (`renderer:navigation-ready`) instead of
// relying solely on `did-finish-load`, because renderer bootstrap awaits async
// preload IPC before registering `onNavigate`. Targets dispatched before ready
// are queued and flushed in order once the renderer attaches its listener.
export function createRendererNavigationQueue(): RendererNavigationQueue {
  const states = new WeakMap<NavigationWindow, { ready: boolean; pending: string[] }>()

  function getOrCreate(window: NavigationWindow): { ready: boolean; pending: string[] } {
    let state = states.get(window)
    if (!state) {
      state = { ready: false, pending: [] }
      states.set(window, state)
    }
    return state
  }

  return {
    track(window) {
      getOrCreate(window)
    },
    markNotReady(window) {
      getOrCreate(window).ready = false
    },
    markReady(window) {
      if (window.isDestroyed()) {
        states.delete(window)
        return
      }
      const state = getOrCreate(window)
      state.ready = true
      if (state.pending.length === 0) return
      const queued = state.pending.splice(0)
      for (const target of queued) {
        if (window.isDestroyed()) break
        window.webContents.send(RENDERER_NAVIGATE_CHANNEL, target)
      }
    },
    clear(window) {
      states.delete(window)
    },
    dispatch(window, target) {
      if (window.isDestroyed()) {
        states.delete(window)
        return
      }
      const state = getOrCreate(window)
      if (!state.ready || window.webContents.isLoading()) {
        if (state.pending[state.pending.length - 1] !== target) {
          state.pending.push(target)
        }
        return
      }
      window.webContents.send(RENDERER_NAVIGATE_CHANNEL, target)
    },
  }
}

// A cold-start deep link arrives before any renderer exists. Register the
// continuation before starting the load so fast local protocol responses
// cannot race past it; only then may Main send route state over IPC.
export function loadRendererThen(
  window: RendererLoadWindow,
  loadRenderer: () => void,
  afterLoad: () => void,
): void {
  window.webContents.once('did-finish-load', () => {
    if (window.isDestroyed()) return
    afterLoad()
  })
  loadRenderer()
}
