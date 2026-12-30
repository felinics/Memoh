import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { useLocation, useRouter } from '@tanstack/react-router'
import { toast } from 'sonner'
import { getPublicOrigin } from '@/data'
import {
  buildTargetHref,
  findDomainEntryForTarget,
  getTargetAncestors,
  isTargetPrefix,
  isValidTargetKey,
  resolveTargetKey,
  resolveTargetOutcome,
  type TargetInvocation,
  type TargetManifest,
  type TargetOutcome,
} from '@memohai/core/targets'
import {
  DEFAULT_HIGHLIGHT_DURATION_MS,
  TargetHostProvider,
  scrollAndFocusTarget,
  type TargetHostValue,
  type UiTargetGateStatus,
} from '@memohai/ui/targets'
import { getMessages } from '@/infra/i18n'
import { normalizeLocationHash, normalizeLocationSearch } from '@/shared/routing/return-to'
import { matchesRoutePattern } from '@/shared/routing/route-pattern'
import { buildSettingsHash, isAppearanceAdvancedTarget, navigateToSettings, parseSettingsHash, useSettingsPages } from '@/shared/routing/settings-hash'
import {
  TargetOrchestratorProvider,
  invokeRegisteredTarget,
  registerTargetInvoker,
  type TargetOrchestratorContextValue,
} from '@/shared/targets'
import {
  buildHostNavigationUrl,
  interpolateRouteTemplate,
  extractTargetInvocation,
  stripTargetFromLocation,
  type TargetLocationSnapshot,
} from './url'

const TARGET_TIMEOUT_MS = 5000
const UNKNOWN_TARGET_DELAY_MS = 50

// One user click is one request, even if it repeats the same destination.
// A URL request keeps its identity across re-renders until the URL is consumed.
type RequestToken = TargetInvocation | string

function hasBlockingBarrier(barriers: ReadonlyMap<string, string>, target: string): boolean {
  for (const prefix of barriers.values()) {
    if (isTargetPrefix(prefix, target) || isTargetPrefix(target, prefix)) return true
  }
  return false
}

function buildLocationSignature(location: TargetLocationSnapshot): string {
  return `${location.pathname}${normalizeLocationSearch(location.searchStr)}${normalizeLocationHash(location.hash)}`
}

function isElementReadyForTarget(el: HTMLElement): boolean {
  if (!el.isConnected) return false
  if (el.closest('[inert], [aria-hidden="true"]')) return false
  const rect = el.getBoundingClientRect()
  if (!rect.width || !rect.height || getComputedStyle(el).visibility === 'hidden') return false

  // A collapsed panel can clip a child that still has its full layout size.
  for (let parent = el.parentElement; parent && parent !== document.body; parent = parent.parentElement) {
    const bounds = parent.getBoundingClientRect()
    if (bounds.width && bounds.height) continue
    const { overflowX, overflowY } = getComputedStyle(parent)
    if (overflowX === 'hidden' || overflowY === 'hidden') return false
  }
  return true
}

function notifyTargetOutcome(outcome: TargetOutcome, invocation: TargetInvocation) {
  const m = getMessages()
  if (outcome.status === 'forbidden') {
    toast.error(m.errors_http_forbidden())
  } else if (outcome.status === 'fallback' && isValidTargetKey(invocation.target)) {
    toast.info(m.common_targetNotFound(), {
      action: { label: m.common_retry(), onClick: () => { invokeRegisteredTarget(invocation) } },
    })
  }
}

export function TargetOrchestrator({ children, manifest }: {
  readonly children: ReactNode
  readonly manifest: TargetManifest
}) {
  const router = useRouter()
  const location = useLocation({
    select: (loc) => ({
      pathname: loc.pathname,
      searchStr: loc.searchStr,
      hash: normalizeLocationHash(loc.hash),
    }),
    structuralSharing: true,
  })
  const [manual, setManual] = useState<TargetInvocation | null>(null)
  const [activeRequest, setActiveRequest] = useState<{ token: RequestToken; key: string } | null>(null)
  const [highlight, setHighlight] = useState<{ key: string; element: HTMLElement } | null>(null)
  const highlightedTarget = highlight?.key ?? null

  const pagesRef = useRef(new Map<string, HTMLElement>())
  const registryRef = useRef(new Map<string, HTMLElement>())
  const barriersRef = useRef(new Map<string, string>())
  const gatesRef = useRef(new Map<string, UiTargetGateStatus>())
  const evaluateRef = useRef<((presented?: string) => void) | null>(null)
  const lastSettledTokenRef = useRef<RequestToken | null>(null)
  const navigatedTokenRef = useRef<RequestToken | null>(null)

  const effectiveInvocation = useMemo(() => manual ?? extractTargetInvocation(location), [manual, location])
  const locationSignature = buildLocationSignature(location)
  const invocationToken = manual ?? (effectiveInvocation ? locationSignature : null)
  const activeTarget = activeRequest?.token === invocationToken ? activeRequest.key : null
  const key = effectiveInvocation && resolveTargetKey(effectiveInvocation.target, manifest.moved)
  const domain = key ? findDomainEntryForTarget(key, manifest.domains) : null
  const needsBotContext = effectiveInvocation?.source === 'url'
    && !effectiveInvocation.params?.handle && domain?.hostRoute === '/@{$handle}'

  const mobile = useSettingsPages()
  const currentRequest = useEffectEvent(() => ({
    location, manifest, invocation: effectiveInvocation, mobile, key, domain,
  }))

  useEffect(() => {
    if (!invocationToken) {
      lastSettledTokenRef.current = null
      return
    }

    const request = currentRequest()
    const { invocation, location: current, mobile } = request
    if (!invocation || lastSettledTokenRef.current === invocationToken) return

    const controller = new AbortController()
    const { signal } = controller
    const replace = (href: string) => {
      const samePage = new URL(href, window.location.href).pathname === current.pathname
      router.history.replace(href, samePage ? router.history.location.state : undefined)
    }

    const finish = (outcome?: TargetOutcome) => {
      if (signal.aborted) return
      lastSettledTokenRef.current = invocationToken
      controller.abort()
      setActiveRequest(null)
      setManual(null)

      if (outcome?.focusKey) {
        const element = registryRef.current.get(outcome.focusKey)
        if (element && isElementReadyForTarget(element)) {
          setHighlight({ key: outcome.focusKey, element })
        }
      }

      // A late completion must never replace the user's next destination.
      const latest = currentRequest().location
      if (buildLocationSignature(latest) === locationSignature) {
        const stripped = stripTargetFromLocation(latest)
        if (stripped !== locationSignature) replace(stripped)
      }
      if (outcome) notifyTargetOutcome(outcome, invocation)
    }

    if (!request.key) {
      finish({ status: 'fallback', focusKey: null })
      return
    }

    let domain = request.domain
    let resolvedKey = request.key
    if (domain?.hostRoute && domain.missingParamTarget
      && !interpolateRouteTemplate(domain.hostRoute, invocation.params)
      && !matchesRoutePattern(domain.hostRoute, current.pathname)) {
      resolvedKey = domain.missingParamTarget
      domain = findDomainEntryForTarget(resolvedKey, request.manifest.domains)
    }
    // The mobile subpage must survive removal of the one-shot target.
    const host = domain && mobile && isAppearanceAdvancedTarget(resolvedKey)
      ? { ...domain, hostHash: buildSettingsHash('general', 'advanced') }
      : domain
    const pendingHostNavHref = host
      ? buildHostNavigationUrl(host, current, invocation.params)
      : null
    if (pendingHostNavHref) {
      if (invocation.source === 'url') {
        replace(pendingHostNavHref)
      } else if (navigatedTokenRef.current !== invocationToken) {
        navigatedTokenRef.current = invocationToken
        const url = new URL(pendingHostNavHref, window.location.href)
        if (url.pathname === current.pathname && parseSettingsHash(url.hash)) {
          navigateToSettings(router, pendingHostNavHref, false)
        } else {
          router.history.push(pendingHostNavHref)
        }
      } else {
        // A later Back navigation supersedes this request.
        setActiveRequest(null)
        setManual(null)
        return
      }
    }

    // Do not activate controls on the outgoing screen while the host is changing.
    setActiveRequest(pendingHostNavHref ? null : { token: invocationToken, key: resolvedKey })

    // Check the requested control and its ancestors only. A lazy panel can
    // register its parent well before the requested control becomes visible.
    const candidates = getTargetAncestors(resolvedKey)
    // A native screen can focus a control without a DOM node. Its acknowledgement
    // belongs to this request and uses the same gates and URL cleanup as a web target.
    let presented = false
    const resolve = () => resolveTargetOutcome(candidates, gatesRef.current, (candidate) => {
      if (presented && candidate === resolvedKey) return true
      const element = registryRef.current.get(candidate)
      if (element && isElementReadyForTarget(element)) return true
      const page = pagesRef.current.get(candidate)
      return !!page && isElementReadyForTarget(page)
    })
    const evaluate = (nativeTarget?: string) => {
      if (signal.aborted || pendingHostNavHref) return
      if (nativeTarget === resolvedKey) presented = true
      if (hasBlockingBarrier(barriersRef.current, resolvedKey)) return
      const outcome = resolve()
      if (outcome.status !== 'fallback') {
        finish(outcome)
      }
    }
    evaluateRef.current = evaluate

    const cancel = () => finish()
    window.addEventListener('pointerdown', cancel, { capture: true, passive: true, signal })
    window.addEventListener('keydown', cancel, { capture: true, passive: true, signal })

    const observer = new MutationObserver(() => {
      if (registryRef.current.has(resolvedKey) || pagesRef.current.has(resolvedKey)) evaluate()
    })
    observer.observe(document.body, {
      attributes: true,
      attributeFilter: ['inert', 'aria-hidden', 'hidden', 'data-open', 'style', 'class'],
      subtree: true,
    })
    const timeout = setTimeout(() => finish(resolve()), domain ? TARGET_TIMEOUT_MS : UNKNOWN_TARGET_DELAY_MS)
    signal.addEventListener('abort', () => {
      clearTimeout(timeout)
      observer.disconnect()
      evaluateRef.current = null
    }, { once: true })
    evaluate()

    return () => controller.abort()
  }, [invocationToken, locationSignature, router])

  useLayoutEffect(() => {
    if (!highlight) return
    const cleanup = scrollAndFocusTarget(highlight.element)
    const clear = () => setHighlight(null)
    const timer = setTimeout(clear, DEFAULT_HIGHLIGHT_DURATION_MS)
    window.addEventListener('pointerdown', clear, { capture: true, passive: true })
    window.addEventListener('keydown', clear, { capture: true, passive: true })
    return () => {
      clearTimeout(timer)
      window.removeEventListener('pointerdown', clear, { capture: true })
      window.removeEventListener('keydown', clear, { capture: true })
      cleanup()
    }
  }, [highlight])

  // Memoize root context values so pathname switches (with unchanged target state) do not
  // recreate context identities and fan-out re-renders across every TargetHost consumer.
  const hostActions = useMemo(
    () => ({
      targetHref: (key: string) => buildTargetHref(getPublicOrigin(), key),
      registerElement(fullKey: string, element: HTMLElement, kind?: 'page') {
        const registry = kind === 'page' ? pagesRef.current : registryRef.current
        registry.set(fullKey, element)
        evaluateRef.current?.()
        return () => {
          if (registry.get(fullKey) !== element) return
          registry.delete(fullKey)
          evaluateRef.current?.()
        }
      },
      registerPendingBarrier(scopePrefix: string, token: string) {
        barriersRef.current.set(token, scopePrefix)
        evaluateRef.current?.()
        return () => {
          barriersRef.current.delete(token)
          evaluateRef.current?.()
        }
      },
      reportGate(fullKey: string, status: UiTargetGateStatus) {
        gatesRef.current.set(fullKey, status)
        evaluateRef.current?.()
        return () => {
          gatesRef.current.delete(fullKey)
          evaluateRef.current?.()
        }
      },
    }),
    [],
  )

  const hostValue: TargetHostValue = useMemo(
    () => ({ activeTarget, highlightedTarget, ...hostActions }),
    [activeTarget, highlightedTarget, hostActions],
  )

  const orchestratorActions = useMemo(
    () => ({
      invokeTarget(invocation: TargetInvocation) {
        setHighlight(null)
        setManual({ ...invocation })
      },
      notifyTargetPresented(target: string) {
        evaluateRef.current?.(target)
      },
    }),
    [],
  )

  useEffect(() => registerTargetInvoker(orchestratorActions.invokeTarget), [orchestratorActions])

  const orchestratorValue: TargetOrchestratorContextValue = useMemo(
    () => ({
      activeInvocation: effectiveInvocation,
      activeTarget,
      needsBotContext,
      ...orchestratorActions,
    }),
    [effectiveInvocation, activeTarget, needsBotContext, orchestratorActions],
  )

  return (
    <TargetOrchestratorProvider value={orchestratorValue}>
      <TargetHostProvider value={hostValue}>
        {children}
      </TargetHostProvider>
    </TargetOrchestratorProvider>
  )
}
