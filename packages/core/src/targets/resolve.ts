import type { TargetGateStatus, TargetOutcome } from './types'

// Candidates run from the requested control to the outermost page. A parent
// can deny the whole subtree even when the control itself is already mounted.
export function resolveTargetOutcome(
  candidates: readonly string[],
  gates: ReadonlyMap<string, TargetGateStatus>,
  isReady: (key: string) => boolean,
): TargetOutcome {
  let firstAvailable = 0
  for (const [index, key] of candidates.entries()) {
    const gate = gates.get(key)
    if (gate === 'forbidden') return { status: 'forbidden', focusKey: null }
    if (gate === 'unavailable') firstAvailable = index + 1
  }

  const focusKey = candidates.find((key, index) => index >= firstAvailable && isReady(key)) ?? null
  // Only an explicit absence lets us settle on a parent before the timeout.
  if (focusKey && (focusKey === candidates[0] || firstAvailable > 0)) {
    return { status: 'resolved', focusKey }
  }
  return { status: 'fallback', focusKey }
}
