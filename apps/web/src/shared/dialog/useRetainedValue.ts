import { useState } from 'react'

/**
 * Retains the last value while a dialog plays its 100ms closing transition so
 * titles, descriptions, and bodies never collapse or flash empty on frame 1 of close.
 */
export function useRetainedValue<T>(
  value: T | null | undefined,
  active = value != null,
): T | null {
  const normalized = value ?? null
  const [retained, setRetained] = useState<T | null>(normalized)
  if (active && !Object.is(normalized, retained)) {
    setRetained(normalized)
  }
  return active ? normalized : retained
}
