import { create } from 'zustand'
import { onAuthSessionCleared } from '../sync/auth-session'
import { subscribeCurrentTeamId } from '../transport/client'

export interface FeedbackPrefill {
  readonly subject?: string
  readonly body?: string
  readonly botId?: string
}

export interface FeedbackPrefillStoreState {
  readonly open: boolean
  readonly hasDraft: boolean
  readonly pendingSwitch: { proceed: () => void } | null
  readonly prefill: FeedbackPrefill | null
  readonly pendingTicketId: string | null
  openSupport: (prefill?: FeedbackPrefill | null) => void
  setOpen: (open: boolean) => void
  setPrefill: (prefill: FeedbackPrefill | null) => void
  consumePrefill: () => FeedbackPrefill | null
  setPendingTicketId: (ticketId: string | null) => void
  reset: () => void
}

export const useFeedbackPrefillStore = create<FeedbackPrefillStoreState>((set, get) => ({
  open: false,
  hasDraft: false,
  pendingSwitch: null,
  prefill: null,
  pendingTicketId: null,
  openSupport: (prefill) =>
    set((state) => ({
      open: true,
      prefill: prefill !== undefined ? prefill : state.prefill,
    })),
  setOpen: (open) => set({ open }),
  setPrefill: (prefill) => set({ prefill }),
  consumePrefill: () => {
    const current = get().prefill
    if (current) set({ prefill: null })
    return current
  },
  setPendingTicketId: (pendingTicketId) => set({ pendingTicketId }),
  reset: () => set({ open: false, hasDraft: false, pendingSwitch: null, prefill: null, pendingTicketId: null }),
}))

// Keep the draft itself (including local File objects) inside the
// workspace component. Only the pending navigation outlives the user menu.
export function deferFeedbackSwitch(proceed: () => void): boolean {
  if (!useFeedbackPrefillStore.getState().hasDraft) return false
  useFeedbackPrefillStore.setState({ pendingSwitch: { proceed } })
  return true
}

function resetFeedback() {
  useFeedbackPrefillStore.getState().reset()
}

onAuthSessionCleared(resetFeedback)
subscribeCurrentTeamId(resetFeedback)
