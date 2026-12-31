import { useQuery } from '@tanstack/react-query'
import { getSiteIcon, type HandlersSiteIconResponse } from '@memohai/sdk'
import { QUERY_KEY_HEADS } from '../sync/query-keys'

// As in Cloud 1.0, keep only successful lookups for the lifetime of the page.
// React Query shares in-flight requests and can release inactive queries.
const pageIcons = new Map<string, HandlersSiteIconResponse>()

// Never submit a link's path, query or fragment to the icon service.
export function useSiteIconQuery(href: string) {
  const origin = new URL(href).origin
  return useQuery({
    queryKey: [QUERY_KEY_HEADS.siteIcon, origin],
    initialData: () => pageIcons.get(origin),
    queryFn: async () => {
      const { data } = await getSiteIcon({ query: { url: origin } })
      if (!data?.light && !data?.dark && !data?.light_mask && !data?.dark_mask) return null
      pageIcons.set(origin, data)
      return data
    },
    gcTime: 0,
    // A later link may retry a transient failure or empty response.
    staleTime: (query) => query.state.data ? Infinity : 0,
    retry: false,
  })
}
