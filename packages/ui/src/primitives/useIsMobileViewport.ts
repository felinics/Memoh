import { useSyncExternalStore } from 'react';

// Match Tailwind `md` breakpoint even when the browser default font size changes.
export const MOBILE_VIEWPORT_MEDIA_QUERY = '(width < 48rem)';

function subscribeMobileViewport(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return () => {};
  }
  const mediaQueryList = window.matchMedia(MOBILE_VIEWPORT_MEDIA_QUERY);
  if (typeof mediaQueryList.addEventListener !== 'function') {
    return () => {};
  }
  mediaQueryList.addEventListener('change', onStoreChange);
  return () => {
    mediaQueryList.removeEventListener('change', onStoreChange);
  };
}

function getMobileViewportSnapshot(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia(MOBILE_VIEWPORT_MEDIA_QUERY).matches;
}

function getMobileViewportServerSnapshot(): boolean {
  return false;
}

/**
 * Returns `true` when the viewport width is strictly below the `md` breakpoint.
 * Defaults to `false` during SSR so desktop layouts remain unaffected.
 */
export function useIsMobileViewport(): boolean {
  return useSyncExternalStore(subscribeMobileViewport, getMobileViewportSnapshot, getMobileViewportServerSnapshot);
}
