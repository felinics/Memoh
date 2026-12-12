import type { BadgeVariants } from '@felinic/ui'

// Ledger states returned by the project API, including turns waiting for the user.
export function isActive(state: string) {
  return ['accepted', 'running', 'waiting_decision', 'finishing'].includes(state)
}

export function stateTone(state: string): BadgeVariants['variant'] {
  if (state === 'waiting_decision' || state === 'ready') return 'warning'
  if (isActive(state)) return 'info'
  if (state === 'completed') return 'success'
  if (state === 'aborted') return 'secondary'
  return 'destructive'
}
