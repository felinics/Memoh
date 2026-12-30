import {
  ConfirmDialog,
  DetailPane,
  useUiLabels,
  type DetailPaneProps,
} from '@memohai/ui'
import { useRouter } from '@tanstack/react-router'
import { useContext, useLayoutEffect, useRef, useState } from 'react'
import { currentWorkspaceSessionKey, useWorkspaceSessionKey } from '@/data'
import { NativePanel, useNativePanel, type NativeGroup } from '@/shared/settings/native-panel'
import { NativeProviderContext } from './native-providers'
import { ProviderLeaveContext, type ProviderLeaveGuard } from './provider-leave-context'
import { registerPageLeaveGuard } from '@/infra/page-leave'
import { parseSettingsHash } from '@/shared/routing/settings-hash'

export { ProviderLeaveContext, type ProviderLeaveGuard } from './provider-leave-context'

type LeaveAction = () => void
type PendingLeave = { proceed: LeaveAction } | { resolve: (blocked: boolean) => void; traversal: boolean }

export function ProviderDetailPane({ nativeKey, nativeEmpty, ...props }: DetailPaneProps & {
  nativeKey?: string
  nativeEmpty?: NativeGroup | false
}) {
  const native = useNativePanel()
  const register = useContext(ProviderLeaveContext)
  const scope = useWorkspaceSessionKey()
  const labels = useUiLabels()
  const router = useRouter()
  const pending = useRef<PendingLeave | null>(null)
  const [confirming, setConfirming] = useState(false)

  const [requestLeave] = useState((): ProviderLeaveGuard => (proceed) => {
    if (pending.current) return
    pending.current = { proceed }
    setConfirming(true)
  })

  function decide(leave: boolean) {
    const action = pending.current
    pending.current = null
    setConfirming(false)
    if (!action) return
    const confirmed = leave && scope === currentWorkspaceSessionKey()
    if ('resolve' in action) action.resolve(!confirmed)
    else if (confirmed) action.proceed()
  }

  useLayoutEffect(() => {
    if (!props.dirty || !register) return
    register(requestLeave)
    const unregister = registerPageLeaveGuard(() => scope === currentWorkspaceSessionKey())
    const unblock = router.history.block({
      enableBeforeUnload: false,
      blockerFn: ({ action, currentLocation, nextLocation }) => {
        if (scope !== currentWorkspaceSessionKey() || nextLocation.pathname === '/login') return false
        const traversal = action !== 'PUSH' && action !== 'REPLACE'
        const previous = pending.current
        if (previous) {
          if (!traversal) return true
          pending.current = null
          setConfirming(false)
          if (!('resolve' in previous)) return true
          if (!previous.traversal) {
            previous.resolve(true)
            return true
          }
          // A second traversal supersedes the first prompt. Only the latest
          // traversal may be rolled back by the router. Release the old one
          // when the browser is on the original entry, avoiding two rollbacks.
          if (currentLocation.state.__TSR_key === nextLocation.state.__TSR_key) {
            previous.resolve(false)
            return false
          }
          window.addEventListener('popstate', () => previous.resolve(false), { once: true })
          return true
        }
        // A background chat can change its URL while the same editor stays open.
        const current = parseSettingsHash(currentLocation.hash, currentLocation.search)
        const next = parseSettingsHash(nextLocation.hash, nextLocation.search)
        if (current && next?.normalizedHash === current.normalizedHash
          && (!next.target || next.target === current.target)) return false
        return new Promise<boolean>((resolve) => {
          pending.current = { resolve, traversal }
          setConfirming(true)
        })
      },
    })
    return () => {
      unregister()
      unblock()
      register(null)
      if (pending.current && 'resolve' in pending.current) pending.current.resolve(true)
      pending.current = null
    }
  }, [props.dirty, register, requestLeave, router, scope])

  function back() {
    if (!props.dirty) return props.onBack()
    requestLeave(() => {
      props.onDiscard?.()
      props.onBack()
    })
  }

  const page = {
    name: `providers/${nativeKey}`,
    title: typeof props.title === 'string' ? props.title : props.backLabel,
    onBack: back,
    loading: props.loading,
    groups: [nativeEmpty],
  }
  return (
    <>
      {native ? (
        <NativeProviderContext value={page}>
          {props.loading || nativeEmpty ? <NativePanel {...page} groups={props.loading ? [] : page.groups} /> : props.children}
        </NativeProviderContext>
      ) : (
        <DetailPane {...props} onBeforeBack={register ? requestLeave : undefined} />
      )}
      <ConfirmDialog
        open={confirming}
        onOpenChange={(open) => { if (!open) decide(false) }}
        title={labels.unsavedTitle}
        description={labels.unsavedDescription}
        cancelLabel={labels.unsavedCancel}
        confirmLabel={labels.unsavedConfirm}
        onConfirm={() => decide(true)}
      />
    </>
  )
}
