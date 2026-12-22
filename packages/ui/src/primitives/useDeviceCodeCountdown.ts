import { useEffect, useState } from 'react'

function parseExpiresAtMs(expiresAt?: string | number | Date | null): number {
  if (!expiresAt) return 0
  if (expiresAt instanceof Date) {
    const ms = expiresAt.getTime()
    return Number.isNaN(ms) ? 0 : ms
  }
  if (typeof expiresAt === 'number') {
    return Number.isFinite(expiresAt) ? expiresAt : 0
  }
  const ms = new Date(expiresAt).getTime()
  return Number.isNaN(ms) ? 0 : ms
}

function formatCountdown(ms: number): string {
  const totalSec = Math.ceil(Math.max(0, ms) / 1000)
  const minutes = Math.floor(totalSec / 60)
  const seconds = totalSec % 60
  return `${minutes}:${String(seconds).padStart(2, '0')}`
}

export function useDeviceCodeCountdown(expiresAt?: string | number | Date | null) {
  const expiresAtMs = parseExpiresAtMs(expiresAt)
  const [nowMs, setNowMs] = useState(() => Date.now())

  useEffect(() => {
    if (!expiresAtMs) return

    let ticker: ReturnType<typeof setInterval> | undefined

    const syncNow = () => {
      const current = Date.now()
      setNowMs(current)
      if (current >= expiresAtMs && ticker !== undefined) {
        clearInterval(ticker)
        ticker = undefined
      }
    }

    const immediateTimer = setTimeout(syncNow, 0)
    ticker = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
      syncNow()
    }, 1000)

    function handleVisibilityChange() {
      if (document.visibilityState === 'visible') {
        syncNow()
      }
    }

    document.addEventListener('visibilitychange', handleVisibilityChange)
    return () => {
      clearTimeout(immediateTimer)
      if (ticker !== undefined) {
        clearInterval(ticker)
      }
      document.removeEventListener('visibilitychange', handleVisibilityChange)
    }
  }, [expiresAtMs])

  const expired = expiresAtMs > 0 && nowMs >= expiresAtMs
  const remainingLabel = expiresAtMs > 0 ? formatCountdown(expiresAtMs - nowMs) : ''

  return { expired, remainingLabel }
}
