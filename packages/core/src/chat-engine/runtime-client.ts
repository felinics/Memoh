import type {
  RuntimeCursor,
  RuntimeDelta,
  UIRuntimeDeltaEvent,
  UIRuntimeEvent,
  UIRuntimeSnapshotEvent,
  WSClientMessage,
} from './protocol-types'
import {
  applyRuntimeRunPatches,
  createEmptyRuntimeProjection,
  projectRuntimeTranscript,
  reduceRuntimeProjection,
  type RuntimeProjectionState,
} from './runtime-projection'

export interface RuntimeProjectionChange {
  previous: RuntimeProjectionState
  current: RuntimeProjectionState
  event: Exclude<UIRuntimeEvent, { type: 'runtime_dropped' }>
  reconnected?: boolean
}

export interface RuntimeClientDeps {
  send: (message: WSClientMessage) => void
  onProjection: (sessionId: string, change: RuntimeProjectionChange) => void
  /**
   * Production coalesces delta notifications to one per animation frame;
   * tests can inject a synchronous or manual frame scheduler.
   */
  scheduleFrame?: (callback: () => void) => void
}

const defaultScheduleFrame = (callback: () => void) => {
  const raf = (globalThis as { requestAnimationFrame?: (cb: () => void) => unknown }).requestAnimationFrame
  if (typeof raf === 'function') {
    raf(() => callback())
    return
  }
  setTimeout(callback, 16)
}

export function createRuntimeClient({ send, onProjection, scheduleFrame }: RuntimeClientDeps) {
  const schedule = scheduleFrame ?? defaultScheduleFrame
  const subscriptions = new Set<string>()
  const projections = new Map<string, RuntimeProjectionState>()
  const awaitingSnapshots = new Set<string>()
  let connected = false

  function sendSubscribe(sessionId: string) {
    if (!connected) return
    const state = projections.get(sessionId)
    const cursor: RuntimeCursor | undefined = state?.epoch
      ? { epoch: state.epoch, seq: state.seq }
      : undefined
    try {
      send({
        type: 'runtime_subscribe',
        session_id: sessionId,
        ...(cursor ? { cursor } : {}),
      })
    } catch {
      // The socket lifecycle will call onConnected again after reconnect.
    }
  }

  function subscribe(sessionId: string) {
    const sid = sessionId.trim()
    if (!sid) return
    const alreadySubscribed = subscriptions.has(sid)
    subscriptions.add(sid)
    if (!alreadySubscribed) {
      awaitingSnapshots.add(sid)
      sendSubscribe(sid)
    }
  }

  function unsubscribe(sessionId: string) {
    const sid = sessionId.trim()
    if (!sid || !subscriptions.delete(sid)) return
    awaitingSnapshots.delete(sid)
    pendingDeltaBatches.delete(sid)
    const previous = projections.get(sid)
    if (previous?.currentRunView) {
      projections.set(sid, {
        ...previous,
        currentRunView: null,
        transcript: projectRuntimeTranscript(null),
      })
    }
    if (connected) {
      try {
        send({ type: 'runtime_unsubscribe', session_id: sid })
      } catch {
        // Closing a subscription is best-effort once the socket is gone.
      }
    }
  }

  function recoverFromSnapshot(sessionId: string) {
    if (!subscriptions.has(sessionId) || awaitingSnapshots.has(sessionId)) return
    pendingDeltaBatches.delete(sessionId)
    awaitingSnapshots.add(sessionId)
    sendSubscribe(sessionId)
  }

  interface PendingDeltaBatch {
    base: RuntimeProjectionState
    deltas: RuntimeDelta[]
    epoch: string
    seq: number
    lastEvent: UIRuntimeDeltaEvent
  }
  const pendingDeltaBatches = new Map<string, PendingDeltaBatch>()
  let flushScheduled = false

  function flushDeltaBatch(sid: string) {
    const batch = pendingDeltaBatches.get(sid)
    if (!batch) return
    pendingDeltaBatches.delete(sid)
    if (!subscriptions.has(sid)) return
    const currentRunView = applyRuntimeRunPatches(batch.base.currentRunView, batch.deltas)
    const current: RuntimeProjectionState = {
      ...batch.base,
      sessionId: sid,
      epoch: batch.epoch,
      seq: batch.seq,
      currentRunView,
      transcript: projectRuntimeTranscript(currentRunView),
    }
    projections.set(sid, current)
    onProjection(sid, {
      previous: batch.base, current, event: batch.lastEvent,
    })
  }

  function flushDeltaBatches() {
    for (const sid of pendingDeltaBatches.keys()) flushDeltaBatch(sid)
  }

  function scheduleDeltaFlush() {
    if (flushScheduled) return
    flushScheduled = true
    schedule(() => {
      flushScheduled = false
      flushDeltaBatches()
    })
  }

  function handleSnapshot(event: UIRuntimeSnapshotEvent) {
    const sid = typeof event.session_id === 'string' ? event.session_id.trim() : ''
    if (!sid || !subscriptions.has(sid)) return
    const previous = projections.get(sid) ?? createEmptyRuntimeProjection(sid)
    const recovering = awaitingSnapshots.delete(sid)
    if (!recovering && previous.epoch === event.epoch && event.seq <= previous.seq) return
    pendingDeltaBatches.delete(sid)
    const current = reduceRuntimeProjection(previous, event)
    projections.set(sid, current)
    onProjection(sid, { previous, current, event })
  }

  function handleEvent(event: UIRuntimeEvent) {
    const sid = typeof event.session_id === 'string' ? event.session_id.trim() : ''
    if (!sid || !subscriptions.has(sid)) return
    if (event.type === 'runtime_dropped') {
      recoverFromSnapshot(sid)
      return
    }
    if (event.type === 'runtime_snapshot') {
      handleSnapshot(event)
      return
    }

    if (awaitingSnapshots.has(sid)) return
    const delivered = projections.get(sid)
    if (!delivered || !delivered.epoch || event.epoch !== delivered.epoch) {
      recoverFromSnapshot(sid)
      return
    }
    const pending = pendingDeltaBatches.get(sid)
    const latestSeq = pending?.seq ?? delivered.seq
    if (event.seq <= latestSeq) return
    if (event.seq !== latestSeq + 1) {
      recoverFromSnapshot(sid)
      return
    }
    if (pending) {
      pending.deltas.push(event.delta)
      pending.epoch = event.epoch
      pending.seq = event.seq
      pending.lastEvent = event
    } else {
      pendingDeltaBatches.set(sid, {
        base: delivered,
        deltas: [event.delta],
        epoch: event.epoch,
        seq: event.seq,
        lastEvent: event,
      })
    }
    if (event.delta.current_run_view?.request_user_turn
      || (event.delta.current_run_view?.user_turns?.length ?? 0) > 0
      || (event.delta.current_run_view?.steer_turns?.length ?? 0) > 0
      || (event.delta.user_turn_upserts?.length ?? 0) > 0
      || (event.delta.steer_turn_upserts?.length ?? 0) > 0) {
      flushDeltaBatch(sid)
      return
    }
    scheduleDeltaFlush()
  }

  function onConnected() {
    connected = true
    for (const sessionId of subscriptions) {
      awaitingSnapshots.add(sessionId)
      sendSubscribe(sessionId)
    }
  }

  function onDisconnected() {
    connected = false
  }

  function projection(sessionId: string): RuntimeProjectionState | undefined {
    return projections.get(sessionId.trim())
  }

  function reset() {
    subscriptions.clear()
    projections.clear()
    awaitingSnapshots.clear()
    pendingDeltaBatches.clear()
    flushScheduled = false
    connected = false
  }

  return {
    subscribe,
    unsubscribe,
    handleEvent,
    onConnected,
    onDisconnected,
    projection,
    reset,
  }
}

export type RuntimeClient = ReturnType<typeof createRuntimeClient>
