import { useEffect, useRef, type RefObject } from 'react';
import { buildHrefWithUpdatedSearch, useOptionalPortalLocation } from './routerLocation';

const MAX_WAIT_MS = 3000;
const HIGHLIGHT_DURATION_MS = 1800;

export interface UseDeepLinkFocusOptions {
  /** Maximum time to wait for the anchor target to become visible in the DOM. Defaults to 3000ms. */
  readonly maxWaitMs?: number;
  /** Duration of the arrival highlight attribute in ms. Defaults to 1800ms. */
  readonly highlightDurationMs?: number;
  /** Disables automatic focus/scroll when false. Defaults to true. */
  readonly enabled?: boolean;
}

function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

function isTargetReady(el: HTMLElement | null): el is HTMLElement {
  if (!el || !el.isConnected || el.hidden) {
    return false;
  }
  if (el.closest('[hidden], [inert]')) {
    return false;
  }
  if (typeof window !== 'undefined' && typeof window.getComputedStyle === 'function') {
    const style = window.getComputedStyle(el);
    if (style.display === 'none' || style.visibility === 'hidden') {
      return false;
    }
  }
  return true;
}

function resolveFocusMatch(
  searchStr: string,
  hash: string,
  anchorId: string,
): { readonly matched: boolean; readonly viaQuery: boolean } {
  if (!anchorId) return { matched: false, viaQuery: false };
  const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr);
  const queryFocus = params.get('focus')?.trim() ?? '';
  if (queryFocus) {
    return { matched: queryFocus === anchorId, viaQuery: true };
  }
  const hashFocus = hash.replace(/^#/, '').trim();
  if (hashFocus && hashFocus === anchorId) {
    return { matched: true, viaQuery: false };
  }
  return { matched: false, viaQuery: false };
}

/**
 * Coordinates deterministic deep-link arrival for a semantic anchor element when the current URL
 * targets it via ?focus=<id> (or #<id>):
 * - Waits up to maxWaitMs using bounded requestAnimationFrame + targeted parent observation
 * - Scrolls smoothly (or instantly under prefers-reduced-motion)
 * - Moves keyboard focus with temporary tabIndex=-1 (restored on blur)
 * - Applies data-deeplink-highlight="true" for 1800ms (cancelled early on pointerdown / keydown)
 * - Scrubs ?focus= via router replace: true so subsequent state changes never re-scroll
 */
export function useDeepLinkFocus(
  anchorId: string,
  targetRef: RefObject<HTMLElement | null>,
  options: UseDeepLinkFocusOptions = {},
): void {
  const { maxWaitMs = MAX_WAIT_MS, highlightDurationMs = HIGHLIGHT_DURATION_MS, enabled = true } = options;
  const location = useOptionalPortalLocation();
  const clearActiveEffectsRef = useRef<(() => void) | null>(null);
  const lastHashConsumedRef = useRef<string | null>(null);

  const match = enabled
    ? resolveFocusMatch(location.searchStr, location.hash, anchorId)
    : { matched: false, viaQuery: false };

  // Clean up highlight timers, listeners, and temporary tabIndex only on unmount (not when ?focus= is scrubbed).
  useEffect(() => {
    return () => {
      clearActiveEffectsRef.current?.();
      clearActiveEffectsRef.current = null;
    };
  }, []);

  useEffect(() => {
    if (!match.matched) {
      if (!location.hash) {
        lastHashConsumedRef.current = null;
      }
      return undefined;
    }

    if (!match.viaQuery && lastHashConsumedRef.current === location.href) {
      return undefined;
    }

    let cancelled = false;
    let frameId: number | null = null;
    let deadlineTimer: number | null = null;
    let parentObserver: MutationObserver | null = null;
    const startedAt = Date.now();

    const stopWaiting = () => {
      if (frameId !== null && typeof window !== 'undefined') {
        window.cancelAnimationFrame(frameId);
        frameId = null;
      }
      if (deadlineTimer !== null && typeof window !== 'undefined') {
        window.clearTimeout(deadlineTimer);
        deadlineTimer = null;
      }
      if (parentObserver) {
        parentObserver.disconnect();
        parentObserver = null;
      }
    };

    const activateElement = (el: HTMLElement) => {
      stopWaiting();
      if (cancelled) return;

      clearActiveEffectsRef.current?.();
      clearActiveEffectsRef.current = null;

      if (!match.viaQuery) {
        lastHashConsumedRef.current = location.href;
      }

      const reduced = prefersReducedMotion();
      if (typeof el.scrollIntoView === 'function') {
        el.scrollIntoView({
          behavior: reduced ? 'auto' : 'smooth',
          block: 'start',
          inline: 'nearest',
        });
      }

      const hadTabIndex = el.hasAttribute('tabindex');
      let tabIndexCleanup: (() => void) | null = null;
      if (!hadTabIndex) {
        el.setAttribute('tabindex', '-1');
        const onBlur = () => {
          el.removeAttribute('tabindex');
          el.removeEventListener('blur', onBlur);
          tabIndexCleanup = null;
        };
        el.addEventListener('blur', onBlur);
        tabIndexCleanup = () => {
          el.removeEventListener('blur', onBlur);
          el.removeAttribute('tabindex');
        };
      }
      el.focus({ preventScroll: true });

      el.setAttribute('data-deeplink-highlight', 'true');

      let highlightTimer: number | null = null;
      const clearHighlight = () => {
        if (highlightTimer !== null && typeof window !== 'undefined') {
          window.clearTimeout(highlightTimer);
          highlightTimer = null;
        }
        if (typeof window !== 'undefined') {
          window.removeEventListener('pointerdown', clearHighlight, true);
          window.removeEventListener('keydown', clearHighlight, true);
        }
        el.removeAttribute('data-deeplink-highlight');
      };

      if (typeof window !== 'undefined') {
        window.addEventListener('pointerdown', clearHighlight, true);
        window.addEventListener('keydown', clearHighlight, true);
        highlightTimer = window.setTimeout(clearHighlight, highlightDurationMs);
      }

      clearActiveEffectsRef.current = () => {
        clearHighlight();
        tabIndexCleanup?.();
        tabIndexCleanup = null;
      };

      if (match.viaQuery) {
        const scrubbedHref = buildHrefWithUpdatedSearch(location.href, { focus: null });
        if (scrubbedHref !== location.href) {
          location.navigateHref(scrubbedHref, { replace: true });
        }
      }
    };

    const attempt = () => {
      if (cancelled) return;
      const el = targetRef.current;
      if (isTargetReady(el)) {
        activateElement(el);
        return;
      }
      if (Date.now() - startedAt >= maxWaitMs) {
        stopWaiting();
        return;
      }
      if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
        frameId = window.requestAnimationFrame(attempt);
      }
    };

    // Defer initial check by one animation frame so modal scroll resets commit first.
    if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
      frameId = window.requestAnimationFrame(attempt);
      deadlineTimer = window.setTimeout(stopWaiting, maxWaitMs);
      const container = targetRef.current?.parentElement;
      if (container && container !== document.body && typeof MutationObserver !== 'undefined') {
        parentObserver = new MutationObserver(() => {
          if (!cancelled && isTargetReady(targetRef.current)) {
            activateElement(targetRef.current);
          }
        });
        parentObserver.observe(container, { childList: true, attributes: true, attributeFilter: ['hidden', 'inert'] });
      }
    } else if (isTargetReady(targetRef.current)) {
      activateElement(targetRef.current);
    }

    return () => {
      cancelled = true;
      stopWaiting();
    };
  }, [highlightDurationMs, location, match.matched, match.viaQuery, maxWaitMs, targetRef]);
}
