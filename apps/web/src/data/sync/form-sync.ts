import { useCallback, useEffect, useRef, useState } from 'react'
import { shouldPreserveIdempotencyKeyOnError } from '../transport/errors'

export { shouldPreserveIdempotencyKeyOnError }

export function reconcileServerRecord<T extends Record<string, unknown>>(params: {
  form: T
  synced: T
  server: T
  hardReset: boolean
}): { nextForm: T; nextSynced: T } {
  const { form, synced, server, hardReset } = params
  if (hardReset) {
    return {
      nextForm: { ...server },
      nextSynced: { ...server },
    }
  }

  const nextForm: Record<string, unknown> = { ...form }
  const keys = new Set([...Object.keys(server), ...Object.keys(synced), ...Object.keys(form)])
  for (const key of keys) {
    if (JSON.stringify(form[key]) !== JSON.stringify(synced[key])) {
      continue
    }
    if (key in server) {
      nextForm[key] = server[key]
    } else {
      delete nextForm[key]
    }
  }
  return {
    nextForm: nextForm as T,
    nextSynced: { ...server },
  }
}

export interface UseServerSyncedStateOptions<S, T extends Record<string, unknown>> {
  source: S
  identity: (source: S) => string
  server: (source: S) => T
  onSync?: (hardReset: boolean, synced: T) => void
}

export interface ServerSyncedStateHandle<T extends Record<string, unknown>> {
  form: T
  synced: T
  setForm: (updater: T | ((prev: T) => T)) => void
  setField: <K extends keyof T>(key: K, value: T[K]) => void
  isDirty: boolean
  markClean: (baseline?: T, nextIdentity?: string) => void
}

export function useServerSyncedState<S, T extends Record<string, unknown>>(
  options: UseServerSyncedStateOptions<S, T>,
): ServerSyncedStateHandle<T> {
  const initialIdentity = options.identity(options.source)
  const initialServer = options.server(options.source)

  const lastIdentityRef = useRef<string>(initialIdentity)
  const syncedRef = useRef<T>({ ...initialServer })
  const formRef = useRef<T>({ ...initialServer })
  const [form, setFormState] = useState<T>(() => ({ ...initialServer }))
  const [synced, setSyncedState] = useState<T>(() => ({ ...initialServer }))

  const setForm = useCallback((updater: T | ((prev: T) => T)) => {
    setFormState((prev) => {
      const next = typeof updater === 'function' ? (updater as (p: T) => T)(prev) : updater
      formRef.current = next
      return next
    })
  }, [])

  const setField = useCallback(<K extends keyof T>(key: K, value: T[K]) => {
    setForm((prev) => ({ ...prev, [key]: value }))
  }, [setForm])

  const markClean = useCallback((baseline?: T, nextIdentity?: string) => {
    const nextSynced = baseline ? { ...baseline } : { ...formRef.current }
    syncedRef.current = nextSynced
    setSyncedState(nextSynced)
    if (nextIdentity !== undefined) {
      lastIdentityRef.current = nextIdentity
    }
  }, [])

  const currentIdentity = options.identity(options.source)
  const currentServer = options.server(options.source)
  const serverSnapshotKey = JSON.stringify(currentServer)

  useEffect(() => {
    const hardReset = currentIdentity !== lastIdentityRef.current
    lastIdentityRef.current = currentIdentity
    const { nextForm, nextSynced } = reconcileServerRecord({
      form: formRef.current,
      synced: syncedRef.current,
      server: currentServer,
      hardReset,
    })
    formRef.current = nextForm
    syncedRef.current = nextSynced
    setFormState(nextForm)
    setSyncedState(nextSynced)
    options.onSync?.(hardReset, nextSynced)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- Only identity or snapshot changes should reconcile edits, not new option objects.
  }, [currentIdentity, serverSnapshotKey])

  const isDirty = JSON.stringify(form) !== JSON.stringify(synced)

  return {
    form,
    synced,
    setForm,
    setField,
    isDirty,
    markClean,
  }
}

export interface IdempotencyKey {
  forPayload: (fingerprint: string) => string
  reset: () => void
  onError: (error: unknown) => boolean
}

export function createIdempotencyKey(
  generate: () => string = () => crypto.randomUUID(),
): IdempotencyKey {
  let key = ''
  let currentFingerprint = ''

  return {
    forPayload(fingerprint: string): string {
      if (!key || fingerprint !== currentFingerprint) {
        key = generate()
        currentFingerprint = fingerprint
      }
      return key
    },
    reset(): void {
      key = ''
      currentFingerprint = ''
    },
    onError(error: unknown): boolean {
      const preserve = shouldPreserveIdempotencyKeyOnError(error)
      if (!preserve) {
        key = ''
        currentFingerprint = ''
      }
      return preserve
    },
  }
}

export interface FileMetaLike {
  name: string
  size: number
  lastModified: number
  type: string
}

export function payloadFingerprint(
  fields: Record<string, string | number | boolean | undefined>,
  filesMeta: readonly FileMetaLike[] = [],
): string {
  return JSON.stringify({
    fields,
    files: filesMeta.map((file) => [file.name, file.size, file.lastModified, file.type]),
  })
}
