import { hashKey, QueryClient } from '@tanstack/react-query'
import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalRemove, safeLocalSet } from '@/infra/tab-storage'
import {
  deepStripSecrets,
  LEGACY_QUERY_CACHE_STORAGE_KEY,
  QUERY_CACHE_STORAGE_KEY,
  registerQueryCachePersistenceHooks,
  registerTeamSwitchHook,
} from './auth-session'
import { apiErrorStatus } from '../transport/errors'
import { CURRENT_USER_QUERY_KEY, isPersistableQueryKey, QUERY_KEY_HEADS } from './query-keys'

const SAVE_DEBOUNCE_MS = 1000

interface PersistedQueryEntry {
  queryKey: readonly unknown[]
  data: unknown
  dataUpdatedAt: number
}

export function createAppQueryClient(options: { persist?: boolean } = {}): QueryClient {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        staleTime: 30_000,
        gcTime: 5 * 60_000,
        refetchOnWindowFocus: false,
        retry: (failureCount, error) => {
          const status = apiErrorStatus(error)
          if (status === 401 || status === 403 || status === 404) return false
          return failureCount < 1
        },
      },
      mutations: {
        retry: false,
      },
    },
  })

  if (options.persist !== false) {
    attachQueryCachePersistence(queryClient)
  }

  return queryClient
}

function attachQueryCachePersistence(queryClient: QueryClient): void {
  const identityHash = hashKey(CURRENT_USER_QUERY_KEY)
  const edition = getBrowserHost().getRuntimeConfig().edition
  let ownerId: string | undefined
  let saveTimer: ReturnType<typeof setTimeout> | undefined
  let idleHandle: number | undefined

  const cancelPendingSave = () => {
    if (saveTimer !== undefined) {
      clearTimeout(saveTimer)
      saveTimer = undefined
    }
    if (idleHandle !== undefined && typeof window !== 'undefined' && 'cancelIdleCallback' in window) {
      window.cancelIdleCallback(idleHandle)
      idleHandle = undefined
    }
  }

  const removeFromDisk = () => {
    safeLocalRemove(QUERY_CACHE_STORAGE_KEY)
    safeLocalRemove(LEGACY_QUERY_CACHE_STORAGE_KEY)
  }

  const saveNow = () => {
    const entries: PersistedQueryEntry[] = []
    for (const query of queryClient.getQueryCache().getAll()) {
      if (query.state.status !== 'success') continue
      if (!isPersistableQueryKey(query.queryKey)) continue
      entries.push({
        queryKey: query.queryKey,
        data: deepStripSecrets(query.state.data),
        dataUpdatedAt: query.state.dataUpdatedAt,
      })
    }
    if (entries.length === 0) {
      removeFromDisk()
      return
    }
    safeLocalSet(QUERY_CACHE_STORAGE_KEY, JSON.stringify({ edition, ownerId, entries }))
  }

  const scheduleSave = () => {
    if (saveTimer !== undefined || idleHandle !== undefined) return
    saveTimer = setTimeout(() => {
      saveTimer = undefined
      if (typeof window !== 'undefined' && 'requestIdleCallback' in window) {
        idleHandle = window.requestIdleCallback(
          () => {
            idleHandle = undefined
            saveNow()
          },
          { timeout: 2000 },
        )
      } else {
        saveNow()
      }
    }, SAVE_DEBOUNCE_MS)
  }

  // Membership in the same team does not imply access to the same bots or
  // sessions. Do not even mount a cached bot until we have the actual login.
  const restore = (id: string) => {
    if (ownerId === id) return
    cancelPendingSave()
    if (ownerId) {
      queryClient.removeQueries({ predicate: (query) => isPersistableQueryKey(query.queryKey) })
    }
    ownerId = id
    const stored = safeLocalGet(QUERY_CACHE_STORAGE_KEY)
    if (!stored) return
    try {
      const snapshot = JSON.parse(stored)
      // Unscoped snapshots from early builds cannot be attributed to a login.
      if (snapshot?.ownerId !== id || snapshot.edition !== edition || !Array.isArray(snapshot.entries)) return
      for (const entry of snapshot.entries as PersistedQueryEntry[]) {
        if (!Array.isArray(entry?.queryKey) || !isPersistableQueryKey(entry.queryKey)) continue
        if (queryClient.getQueryState(entry.queryKey)) continue
        queryClient.setQueryData(entry.queryKey, entry.data, { updatedAt: 0 })
      }
    } catch {
      removeFromDisk()
    }
  }

  queryClient.getQueryCache().subscribe((event) => {
    if (event.type === 'updated' && event.query.queryHash === identityHash && event.action.type === 'success') {
      const user = queryClient.getQueryData<{ id?: string }>(CURRENT_USER_QUERY_KEY)
      if (typeof user?.id === 'string' && user.id.trim()) restore(user.id.trim())
    }
    if (
      (event.type === 'updated' || event.type === 'removed')
      && isPersistableQueryKey(event.query.queryKey)
    ) {
      scheduleSave()
    }
  })

  registerQueryCachePersistenceHooks({
    cancelPendingSave,
    removeFromDisk,
    clearInMemory: async () => {
      await queryClient.cancelQueries()
      queryClient.clear()
      ownerId = undefined
    },
  })

  registerTeamSwitchHook('query-client', async ({ nextTeamId }) => {
    await queryClient.cancelQueries({
      predicate: (query) => {
        const head = query.queryKey[0]
        if (head === QUERY_KEY_HEADS.auth || head === QUERY_KEY_HEADS.teams) return false
        return !nextTeamId || !query.queryKey.includes(nextTeamId)
      },
    })
  })
}

export const appQueryClient = createAppQueryClient()
