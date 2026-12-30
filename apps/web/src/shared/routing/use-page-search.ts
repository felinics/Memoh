import { useRouterState } from '@tanstack/react-router'
import { normalizeRoutePath } from './return-to'

// TanStack publishes the destination while the outgoing page is still mounted.
// Never let that page parse a different route's query as its own callback.
export function usePageSearch(pathname: string): string | null {
  return useRouterState({
    select: ({ location }) => normalizeRoutePath(location.pathname) === pathname
      ? location.searchStr
      : null,
  })
}
