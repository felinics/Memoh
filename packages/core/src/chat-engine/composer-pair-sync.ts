export interface ComposerPairSyncOptions {
  onRefreshingChange?: (refreshing: boolean) => void
}

/**
 * Coordinates the composer's `(model, effort)` pair across refreshes, picker
 * writes, and message sends using an epoch/revision fence.
 */
export function createComposerPairSync(options: ComposerPairSyncOptions = {}) {
  let epoch = 0
  let read = 0
  let pending = 0
  let unsaved = false
  let readGeneration = 0
  let readHolds = 0
  let writes = Promise.resolve()
  let sending = Promise.resolve()
  let refreshingState = false

  function setRefreshing(next: boolean) {
    if (refreshingState === next) return
    refreshingState = next
    options.onRefreshingChange?.(next)
  }

  async function refresh<T>(load: () => Promise<T>, apply: (value: T) => void) {
    if (pending || unsaved || readHolds) return
    const generation = readGeneration
    const operation = epoch
    const request = ++read
    setRefreshing(true)
    try {
      const value = await load()
      if (operation === epoch && request === read && generation === readGeneration && !pending && !unsaved && !readHolds) {
        apply(value)
      }
    } catch {
      // Keep the displayed cache when offline.
    } finally {
      if (request === read) setRefreshing(false)
    }
  }

  function write<T>(
    load: () => Promise<T>,
    save: (value: T) => Promise<T>,
    apply: (value: T) => void,
    onError?: (error: unknown) => void,
  ) {
    const operation = ++epoch
    pending++
    const barrier = sending
    writes = writes.then(async () => {
      let error: unknown
      let failed = false
      try {
        await barrier
        if (operation !== epoch) return
        const current = await load()
        if (operation !== epoch) return
        const saved = await save(current)
        if (operation !== epoch) return
        apply(saved)
        unsaved = false
      } catch (cause) {
        failed = true
        error = cause
        unsaved = true
      } finally {
        pending--
      }
      if (failed) onError?.(error)
    })
    return writes
  }

  function dropUnsavedChoice() {
    unsaved = false
  }

  function holdReads() {
    readGeneration++
    readHolds++
    let released = false
    return () => {
      if (released) return
      released = true
      readHolds--
    }
  }

  function invalidate() {
    epoch++
    unsaved = false
  }

  function prepareSend() {
    const snapshotEpoch = epoch
    const releaseReads = holdReads()
    let release!: () => void
    const pendingWrite = new Promise<void>((resolve) => { release = resolve })
    sending = Promise.all([sending, pendingWrite]).then(() => {})
    let started = false
    let settled = false
    let confirmationEpoch: number | undefined
    return {
      begin() {
        if (started || settled) return
        started = true
        if (epoch === snapshotEpoch) confirmationEpoch = ++epoch
        pending++
      },
      finish(confirmed: boolean) {
        if (!settled) {
          settled = true
          if (started) pending--
        }
        if (confirmed && confirmationEpoch === epoch) unsaved = false
        release()
      },
      release() {
        releaseReads()
        release()
      },
    }
  }

  function beginSend() {
    const send = prepareSend()
    send.begin()
    return (confirmed: boolean) => {
      send.finish(confirmed)
      send.release()
    }
  }

  return {
    get refreshing(): boolean {
      return refreshingState
    },
    isRefreshing: () => refreshingState,
    refresh,
    write,
    dropUnsavedChoice,
    holdReads,
    beginSend,
    prepareSend,
    invalidate,
  }
}

export type ComposerPairSync = ReturnType<typeof createComposerPairSync>
