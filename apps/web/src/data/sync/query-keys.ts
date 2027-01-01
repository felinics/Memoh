import { editionRuntime } from '@/infra/edition-runtime'

export const QUERY_KEY_HEADS = {
  auth: 'auth',
  capabilities: 'capabilities',
  teams: 'teams',
  sessions: 'sessions',
  providers: 'providers',
} as const

export const CURRENT_USER_QUERY_KEY = [QUERY_KEY_HEADS.auth, 'me'] as const

const EXCLUDED_QUERY_KEY_HEADS: ReadonlySet<string> = new Set<string>([
  // Protobuf chat records contain bigint cursors and cannot round-trip through the JSON cache.
  'v2',
  // A persisted completion flag or identity may belong to a different login.
  QUERY_KEY_HEADS.auth,
  QUERY_KEY_HEADS.capabilities,
  QUERY_KEY_HEADS.providers,
])

const EXCLUDED_QUERY_KEY_SCOPES: ReadonlySet<string> = new Set<string>([
  `${QUERY_KEY_HEADS.teams}:invitation-resolve`,
])

export function isPersistableQueryKey(queryKey: readonly unknown[]): boolean {
  const head = queryKey[0]
  if (typeof head !== 'string') return true
  if (EXCLUDED_QUERY_KEY_HEADS.has(head) || editionRuntime.privateQueryHeads?.has(head)) return false
  const scope = queryKey[1]
  if (typeof scope === 'string' && EXCLUDED_QUERY_KEY_SCOPES.has(`${head}:${scope}`)) {
    return false
  }
  return true
}
