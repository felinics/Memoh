import { registerSessionResetHook } from '@/data'
import type { RuntimeStateReader, TeamRuntimeRouteState } from '@/editions/types'

export interface RevalidatingRuntimeStateReader extends RuntimeStateReader {
  clear(): void
  isConfirmed(teamId: string): boolean
  getGeneration(): number
}

const REVALIDATE_COOLDOWN_MS = 60_000

export function createRuntimeSwrReader(
  read: RuntimeStateReader,
): RevalidatingRuntimeStateReader {
  const confirmed = new Set<string>()
  const inFlight = new Set<string>()
  const lastRevalidatedAt = new Map<string, number>()
  let generation = 0

  function record(teamId: string, state: Exclude<TeamRuntimeRouteState, 'no-team'>): void {
    if (state === 'active') {
      confirmed.add(teamId)
      lastRevalidatedAt.set(teamId, Date.now())
      return
    }
    confirmed.delete(teamId)
    lastRevalidatedAt.delete(teamId)
    if (state === 'unauthorized') {
      confirmed.clear()
      lastRevalidatedAt.clear()
    }
  }

  function revalidateInBackground(teamId: string): void {
    if (inFlight.has(teamId)) return
    const lastAt = lastRevalidatedAt.get(teamId) ?? 0
    if (Date.now() - lastAt < REVALIDATE_COOLDOWN_MS) return
    inFlight.add(teamId)
    const startedAt = generation
    void read(teamId)
      .then((state) => {
        if (startedAt === generation) {
          record(teamId, state)
        }
      })
      .catch(() => {
        // Reader converts network errors into states; guard against unexpected rejections.
      })
      .finally(() => {
        inFlight.delete(teamId)
      })
  }

  const reader = (async (teamId: string) => {
    if (confirmed.has(teamId)) {
      revalidateInBackground(teamId)
      return 'active'
    }
    const startedAt = generation
    const state = await read(teamId)
    if (startedAt === generation) {
      record(teamId, state)
    }
    return state
  }) as RevalidatingRuntimeStateReader

  reader.clear = () => {
    generation += 1
    confirmed.clear()
    lastRevalidatedAt.clear()
  }

  reader.isConfirmed = (teamId: string) => confirmed.has(teamId)
  reader.getGeneration = () => generation

  return reader
}

export function bindRuntimeSwrToSessionReset(
  reader: Pick<RevalidatingRuntimeStateReader, 'clear'>,
  hookId = 'runtime-swr',
): () => void {
  return registerSessionResetHook(hookId, () => {
    reader.clear()
  })
}
