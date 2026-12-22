import { useContext, useLayoutEffect, useRef } from 'react'
import { ProviderLeaveContext } from './ProviderDetailPane'

// Provider mutations verify workspace ownership. A successful request can
// still outlive its detail pane or the dialog retained for its exit animation.
export function useProviderViewActive() {
  const closing = useContext(ProviderLeaveContext) === null
  const active = useRef(false)
  useLayoutEffect(() => {
    active.current = !closing
    return () => { active.current = false }
  }, [closing])

  return () => active.current
}
