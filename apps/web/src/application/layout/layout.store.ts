import { PUSH_DRAWER_DEFAULTS } from '@memohai/ui'
import { create } from 'zustand'
import { registerSessionResetHook, registerTeamSwitchHook } from '@/data'
import { readTabScopedRaw, safeLocalGet, safeLocalSet, writeTabScopedRaw } from '@/infra/tab-storage'

const LAYOUT_SIDEBAR_OPEN_STORAGE_KEY = 'memoh:v15:layout:sidebar-open'
export const LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY = 'memoh:v15:layout:sidebar-width'

const { left: LEFT_DRAWER } = PUSH_DRAWER_DEFAULTS

function loadStoredSidebarOpen(): boolean {
  const raw = readTabScopedRaw(LAYOUT_SIDEBAR_OPEN_STORAGE_KEY, { seed: true })
  return raw !== 'false' && raw !== '0'
}

function clampSidebarWidth(value: number): number {
  return Number.isFinite(value)
    ? Math.min(LEFT_DRAWER.maxWidth, Math.max(LEFT_DRAWER.minWidth, Math.round(value)))
    : LEFT_DRAWER.minWidth
}

function loadStoredSidebarWidth(): number {
  const raw = safeLocalGet(LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY)
  if (raw === String(LEFT_DRAWER.compactWidth)) return LEFT_DRAWER.compactWidth
  const parsed = raw ? Number(raw) : NaN
  return Number.isFinite(parsed) ? clampSidebarWidth(parsed) : LEFT_DRAWER.defaultWidth
}

interface LayoutStore {
  readonly sidebarOpen: boolean
  readonly sidebarWidth: number
  readonly tabletSidebarOpen: boolean
  readonly searchOpen: boolean

  toggleSidebar: () => void
  setSidebarOpen: (open: boolean) => void
  setSidebarWidth: (width: number) => void
  setTabletSidebarOpen: (open: boolean) => void
  setSearchOpen: (open: boolean) => void
  toggleSearch: () => void
}

export const useLayoutStore = create<LayoutStore>((set) => ({
  sidebarOpen: loadStoredSidebarOpen(),
  sidebarWidth: loadStoredSidebarWidth(),
  tabletSidebarOpen: false,
  searchOpen: false,

  toggleSidebar: () => set((state) => ({ sidebarOpen: !state.sidebarOpen })),
  setSidebarOpen: (open) => set({ sidebarOpen: open }),
  setSidebarWidth: (width) => {
    const next = width === LEFT_DRAWER.compactWidth ? width : clampSidebarWidth(width)
    safeLocalSet(LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY, String(next))
    set({ sidebarWidth: next })
  },
  setTabletSidebarOpen: (open) => set({ tabletSidebarOpen: open }),
  setSearchOpen: (open) => set({ searchOpen: open }),
  toggleSearch: () => set((state) => ({ searchOpen: !state.searchOpen })),
}))

useLayoutStore.subscribe((state, prev) => {
  if (state.sidebarOpen !== prev.sidebarOpen) {
    writeTabScopedRaw(LAYOUT_SIDEBAR_OPEN_STORAGE_KEY, state.sidebarOpen ? 'true' : 'false', { seed: true })
  }
})

function resetEphemeralLayoutState(): void {
  useLayoutStore.setState({ tabletSidebarOpen: false, searchOpen: false })
}

registerTeamSwitchHook('layout-store', ({ previousTeamId }) => {
  if (previousTeamId) resetEphemeralLayoutState()
})

registerSessionResetHook('layout-store', resetEphemeralLayoutState)
