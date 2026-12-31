import type { HostUpdateBridge, HostUpdateInfo, HostUpdateState } from '@memohai/core/host'
import { useSyncExternalStore } from 'react'
import { getBrowserHost } from './browser-host'

export interface DesktopUpdatesSnapshot {
  readonly bridge: HostUpdateBridge | undefined
  readonly state: HostUpdateState | null
  readonly info: HostUpdateInfo | null
}

const EMPTY_SNAPSHOT: DesktopUpdatesSnapshot = {
  bridge: undefined,
  state: null,
  info: null,
}

let snapshot: DesktopUpdatesSnapshot = EMPTY_SNAPSHOT
let attachedBridge: HostUpdateBridge | undefined
let unsubscribeBridge: (() => void) | null = null
let attachGeneration = 0
let hasFreshState = false
const listeners = new Set<() => void>()

function emitChange(): void {
  for (const listener of listeners) {
    listener()
  }
}

function isSameState(a: HostUpdateState | null, b: HostUpdateState | null): boolean {
  if (a === b) return true
  if (!a || !b) return false
  return (
    a.status === b.status
    && a.autoUpdate === b.autoUpdate
    && a.currentVersion === b.currentVersion
    && a.latestVersion === b.latestVersion
    && a.progress === b.progress
    && a.error === b.error
    && a.releaseNotes === b.releaseNotes
  )
}

function isSameInfo(a: HostUpdateInfo | null, b: HostUpdateInfo | null): boolean {
  if (a === b) return true
  if (!a || !b) return false
  return (
    a.version === b.version
    && a.platform === b.platform
    && a.enabled === b.enabled
  )
}

function setSnapshot(next: DesktopUpdatesSnapshot): void {
  if (
    snapshot.bridge === next.bridge
    && isSameState(snapshot.state, next.state)
    && isSameInfo(snapshot.info, next.info)
  ) {
    return
  }
  snapshot = next
  emitChange()
}

function detachBridge(): void {
  attachGeneration += 1
  hasFreshState = false
  if (unsubscribeBridge) {
    unsubscribeBridge()
    unsubscribeBridge = null
  }
  attachedBridge = undefined
}

function syncBridge(): void {
  const nextBridge = getBrowserHost().updates
  if (nextBridge === attachedBridge && (nextBridge === undefined || unsubscribeBridge !== null)) {
    return
  }

  detachBridge()
  attachedBridge = nextBridge

  if (!nextBridge) {
    setSnapshot(EMPTY_SNAPSHOT)
    return
  }

  const gen = attachGeneration
  setSnapshot({
    bridge: nextBridge,
    state: snapshot.bridge === nextBridge ? snapshot.state : null,
    info: snapshot.bridge === nextBridge ? snapshot.info : null,
  })

  unsubscribeBridge = nextBridge.onStateChanged((nextState) => {
    if (gen !== attachGeneration) return
    hasFreshState = true
    setSnapshot({
      bridge: nextBridge,
      state: nextState,
      info: snapshot.info,
    })
  })

  void nextBridge
    .getState()
    .then((nextState) => {
      if (gen !== attachGeneration || hasFreshState) return
      setSnapshot({
        bridge: nextBridge,
        state: nextState,
        info: snapshot.info,
      })
    })
    .catch((error: unknown) => {
      if (gen === attachGeneration) {
        console.warn('Failed to read desktop update state', error)
      }
    })

  void nextBridge
    .getInfo()
    .then((nextInfo) => {
      if (gen !== attachGeneration) return
      setSnapshot({
        bridge: nextBridge,
        state: snapshot.state,
        info: nextInfo,
      })
    })
    .catch(() => {})
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener)
  syncBridge()
  return () => {
    listeners.delete(listener)
    if (listeners.size === 0) {
      detachBridge()
    }
  }
}

function getSnapshot(): DesktopUpdatesSnapshot {
  return snapshot
}

function getServerSnapshot(): DesktopUpdatesSnapshot {
  return EMPTY_SNAPSHOT
}

export function applyDesktopUpdateState(nextState: HostUpdateState): void {
  const currentBridge = getBrowserHost().updates
  if (!currentBridge) return
  if (attachedBridge && attachedBridge !== currentBridge) return
  hasFreshState = true
  setSnapshot({
    bridge: currentBridge,
    state: nextState,
    info: snapshot.info,
  })
}

export function useDesktopUpdates(): DesktopUpdatesSnapshot {
  return useSyncExternalStore(subscribe, getSnapshot, getServerSnapshot)
}
