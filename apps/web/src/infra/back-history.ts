import type { RouterHistory } from '@tanstack/react-router'

type TrackableHistory = Pick<RouterHistory, 'location' | 'back' | 'replace'>

export interface BackHistoryTracker {
  getDepth: () => number
  canGoBack: () => boolean
  backOr: (fallbackPath: string) => 'back' | 'fallback'
  dispose: () => void
}

export function createBackHistoryTracker(history: TrackableHistory): BackHistoryTracker {
  // A blocked traversal also notifies listeners. Read the committed index
  // directly and keep the original app boundary for authentication and external redirects.
  const startIndex = history.location.state.__TSR_index
  const getDepth = () => Math.max(0, history.location.state.__TSR_index - startIndex)
  const tracker: BackHistoryTracker = {
    getDepth,
    canGoBack: () => getDepth() > 0,
    backOr: (fallbackPath: string) => {
      if (getDepth() > 0) {
        history.back()
        return 'back'
      }
      history.replace(fallbackPath)
      return 'fallback'
    },
    dispose: () => {
      if (activeTracker === tracker) activeTracker = null
    },
  }
  return tracker
}

let activeTracker: BackHistoryTracker | null = null

export function setActiveBackHistoryTracker(tracker: BackHistoryTracker | null): void {
  activeTracker = tracker
}

export function getActiveBackHistoryTracker(): BackHistoryTracker | null {
  return activeTracker
}
