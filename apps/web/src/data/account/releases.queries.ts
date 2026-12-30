import { useQuery } from '@tanstack/react-query'
import { getBrowserHost } from '@/infra/browser-host'
import { useServerCapabilitiesQuery } from './capabilities.queries'

const repository = 'felinics/memoh'
export const latestReleaseUrl = `https://github.com/${repository}/releases/latest`

function newerRelease(current: string, latest: string) {
  const pattern = /^v?(\d+)\.(\d+)\.(\d+)(?:[-+].*)?$/i
  const from = current.trim().match(pattern)
  const to = latest.trim().match(pattern)
  if (!from || !to) return false
  for (let index = 1; index <= 3; index++) {
    const difference = Number(to[index]) - Number(from[index])
    if (difference) return difference > 0
  }
  return current.includes('-') && !latest.includes('-')
}

export function useWebReleaseQuery() {
  const browser = getBrowserHost().kind === 'browser'
  const { data } = useServerCapabilitiesQuery({ enabled: browser })
  const current = data?.serverVersion ?? ''
  return useQuery({
    queryKey: ['web-release', current],
    enabled: browser && Boolean(current),
    staleTime: Infinity,
    retry: false,
    queryFn: async ({ signal }) => {
      const response = await fetch(`https://api.github.com/repos/${repository}/releases/latest`, {
        credentials: 'omit', referrerPolicy: 'no-referrer', signal,
      })
      if (!response.ok) throw new Error(`HTTP ${response.status}`)
      const payload: { tag_name?: string; body?: string } = await response.json()
      const version = payload.tag_name?.trim().replace(/^v/i, '')
      if (!version) throw new Error('Missing release version')
      return { version, notes: payload.body ?? '', available: newerRelease(current, version) }
    },
  })
}
