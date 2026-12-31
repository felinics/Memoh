import type { TargetDomainEntry, TargetMovedRules } from './types.ts'

const MAX_MOVED_HOPS = 5
const SEGMENT_PATTERN = /^[a-z0-9]+(?:-[a-z0-9]+)*$/
const UUID_HYPHENATED_PATTERN =
  /^(?:bot-)?[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
const UUID_COMPACT_PATTERN = /^(?:bot-)?[0-9a-f]{32}$/

export function isValidTargetKey(key: unknown): key is string {
  return typeof key === 'string' && key.split('.').every(segment =>
    SEGMENT_PATTERN.test(segment)
    && !UUID_HYPHENATED_PATTERN.test(segment)
    && !UUID_COMPACT_PATTERN.test(segment),
  )
}

export function isTargetPrefix(prefix: string, target: string): boolean {
  return !!prefix && (target === prefix || target.startsWith(`${prefix}.`))
}

export function getTargetAncestors(key: string): string[] {
  const ancestors = [key]
  for (let i = key.lastIndexOf('.'); i > 0; i = key.lastIndexOf('.', i - 1)) {
    ancestors.push(key.slice(0, i))
  }
  return ancestors
}

// Old links keep their suffix when a whole section moves. Resolve the most
// specific prefix first, both when publishing the catalog and when opening it.
export function resolveTargetKey(key: string, moved: TargetMovedRules): string | null {
  if (!isValidTargetKey(key)) return null
  const chain = [key]
  let current = key
  for (;;) {
    const prefix = getTargetAncestors(current).find(part => Object.hasOwn(moved, part))
    if (!prefix) return current
    const replacement = moved[prefix]
    if (!isValidTargetKey(replacement) || chain.length > MAX_MOVED_HOPS) return null
    const next = replacement + current.slice(prefix.length)
    if (chain.some(previous => isTargetPrefix(previous, next))) return null
    chain.push(next)
    current = next
  }
}

export function findDomainEntryForTarget(
  key: string,
  domains: readonly TargetDomainEntry[],
): TargetDomainEntry | null {
  let best: TargetDomainEntry | null = null
  for (const domain of domains) {
    if (isTargetPrefix(domain.prefix, key) && (!best || domain.prefix.length > best.prefix.length)) {
      best = domain
    }
  }
  return best
}
