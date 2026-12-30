import { getMessages } from '@/infra/i18n'
import { UserFacingError } from '../transport/errors'

// The same query keys are populated by both settings and background prefetch.
// Reject a malformed list before caching it. An empty list invites users to
// configure a new provider, so it must be a confirmed result from the API.
export function providerList<T>(rows: T, key: 'id' | 'provider' = 'id'): T {
  const failure = () => new UserFacingError(getMessages().provider_loadFailed())
  if (!Array.isArray(rows)) throw failure()
  const ids = new Set<string>()
  for (const row of rows) {
    const id = row?.[key]
    if (typeof id !== 'string' || !id.trim() || ids.has(id)) throw failure()
    ids.add(id)
    for (const value of [row.name, row.icon, row.provider, row.client_type, row.display_name,
      row.model_id, row.provider_id, row.type]) {
      if (value != null && typeof value !== 'string') throw failure()
    }
  }
  return rows
}
