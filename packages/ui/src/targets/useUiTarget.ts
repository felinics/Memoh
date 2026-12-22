import { useEffect, useId, useLayoutEffect, useRef } from 'react'
import {
  joinScopePrefix,
  useTargetHost,
  useTargetScopePrefix,
  type UiTargetGateStatus,
} from './context'

export interface UseUiTargetOptions {
  readonly absolute?: boolean
}

export interface UiTargetAttributes {
  readonly 'data-ui-target'?: string
  readonly 'data-ui-target-active'?: 'true'
  readonly 'data-ui-target-highlighted'?: 'true'
}

export interface UseUiTargetResult<T extends HTMLElement = HTMLElement> {
  readonly fullKey: string | undefined
  readonly ref: (node: T | null) => void
  readonly isActive: boolean
  readonly isHighlighted: boolean
  readonly targetProps: UiTargetAttributes
}

function noopRef(): void {}
const EMPTY_TARGET_PROPS: UiTargetAttributes = {}

export function useUiTarget<T extends HTMLElement = HTMLElement>(
  shortKey?: string,
  options: UseUiTargetOptions = {},
): UseUiTargetResult<T> {
  const scopePrefix = useTargetScopePrefix()
  const host = useTargetHost()
  const elementRef = useRef<T | null>(null)
  const unregisterRef = useRef<(() => void) | null>(null)
  const hostRef = useRef(host)
  const fullKeyRef = useRef<string | undefined>(undefined)

  const fullKey = shortKey
    ? options.absolute
      ? shortKey
      : joinScopePrefix(scopePrefix, shortKey)
    : undefined

  useEffect(() => {
    hostRef.current = host
    fullKeyRef.current = fullKey
    unregisterRef.current?.()
    unregisterRef.current = null
    if (host && fullKey && elementRef.current) {
      unregisterRef.current = host.registerElement(fullKey, elementRef.current)
    }
    return () => {
      unregisterRef.current?.()
      unregisterRef.current = null
    }
  }, [host, fullKey])

  function attachElement(node: T | null) {
    if (elementRef.current === node) return
    unregisterRef.current?.()
    unregisterRef.current = null
    elementRef.current = node
    if (node && hostRef.current && fullKeyRef.current) {
      unregisterRef.current = hostRef.current.registerElement(fullKeyRef.current, node)
    }
  }

  const activeTarget = host?.activeTarget ?? null
  const isActive = Boolean(fullKey && activeTarget === fullKey)
  const isHighlighted = Boolean(fullKey && host?.highlightedTarget === fullKey)

  const targetProps: UiTargetAttributes = fullKey
    ? {
        'data-ui-target': fullKey,
        ...(isActive ? { 'data-ui-target-active': 'true' as const } : {}),
        ...(isHighlighted ? { 'data-ui-target-highlighted': 'true' as const } : {}),
      }
    : EMPTY_TARGET_PROPS

  return {
    fullKey,
    ref: fullKey ? attachElement : noopRef,
    isActive,
    isHighlighted,
    targetProps,
  }
}

export function useTargetPendingBarrier(
  isPending: boolean,
  scopeOverride?: string,
): void {
  const scopePrefix = useTargetScopePrefix()
  const host = useTargetHost()
  const barrierId = useId()
  const effectiveScope = scopeOverride ?? scopePrefix

  useEffect(() => {
    if (!isPending || !host?.registerPendingBarrier || !effectiveScope) {
      return
    }
    return host.registerPendingBarrier(effectiveScope, barrierId)
  }, [isPending, host, effectiveScope, barrierId])
}

export function useTargetGate(
  shortKey: string | undefined,
  status: UiTargetGateStatus,
  options: UseUiTargetOptions = {},
): void {
  const scopePrefix = useTargetScopePrefix()
  const host = useTargetHost()
  const fullKey = shortKey
    ? options.absolute
      ? shortKey
      : joinScopePrefix(scopePrefix, shortKey)
    : scopePrefix || undefined

  useEffect(() => {
    if (!host?.reportGate || !fullKey || status === 'allowed') {
      return
    }
    return host.reportGate(fullKey, status)
  }, [host, fullKey, status])
}

// A page can acknowledge navigation without scrolling or highlighting its entire surface.
export function useUiPageTarget(key?: string) {
  const host = useTargetHost()
  return {
    'data-ui-target-page': key,
    ref(node: HTMLElement | null) {
      if (node && key) return host?.registerElement(key, node, 'page')
    },
  }
}

// Only an explicit absence permits an early fallback. Loading and missing
// registrations must keep waiting for the requested control.
export function useTargetAvailability(key: string, available: boolean | undefined) {
  const host = useTargetHost()
  const token = useId()
  // Loading placeholders may register as controls in passive effects.
  useLayoutEffect(() => {
    if (available === undefined) return host?.registerPendingBarrier?.(key, token)
    if (!available) return host?.reportGate?.(key, 'unavailable')
  }, [host, key, token, available])
}
