import { useRouter } from '@tanstack/react-router'
import { useLayoutEffect, useRef } from 'react'
import {
  getAuthRequestVersion,
  getCurrentTeamId,
} from '@/data'

// The URL and cached profile can stay unchanged while the workspace is hidden
// or replaced by the account-change screen. Old requests must not navigate it.
export function useSetupRequest(teamId: string) {
  const router = useRouter()
  const revision = useRef(0)
  useLayoutEffect(() => () => { revision.current++ }, [teamId])

  return () => {
    const entry = router.history.location
    const authVersion = getAuthRequestVersion()
    const started = revision.current
    return {
      authVersion,
      isCurrent: () => started === revision.current && entry === router.history.location
        && teamId === getCurrentTeamId() && authVersion === getAuthRequestVersion(),
    }
  }
}
