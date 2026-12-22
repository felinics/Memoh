import { useSyncExternalStore } from 'react'

export const WIDE_VIEWPORT_MIN_WIDTH = 1024
export const WIDE_VIEWPORT_MEDIA_QUERY = `(min-width: ${WIDE_VIEWPORT_MIN_WIDTH}px)`

function subscribeWideViewport(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return () => {}
  }
  const mediaQueryList = window.matchMedia(WIDE_VIEWPORT_MEDIA_QUERY)
  mediaQueryList.addEventListener('change', onStoreChange)
  return () => {
    mediaQueryList.removeEventListener('change', onStoreChange)
  }
}

function getWideViewportSnapshot(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return true
  }
  return window.matchMedia(WIDE_VIEWPORT_MEDIA_QUERY).matches
}

function getWideViewportServerSnapshot(): boolean {
  return true
}

export function useIsWideViewport(): boolean {
  return useSyncExternalStore(
    subscribeWideViewport,
    getWideViewportSnapshot,
    getWideViewportServerSnapshot,
  )
}
