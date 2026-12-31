import { createContext, useContext, useLayoutEffect, type RefObject } from 'react'

export const SessionViewer = createContext<RefObject<string | null> | null>(null)

export function useSessionViewing(sessionId: string | null) {
  const viewerRef = useContext(SessionViewer)
  useLayoutEffect(() => {
    if (!viewerRef || !sessionId) return
    viewerRef.current = sessionId
    return () => {
      if (viewerRef.current === sessionId) viewerRef.current = null
    }
  }, [viewerRef, sessionId])
}
