import { createContext } from 'react'

export type ProviderLeaveGuard = (proceed: () => void) => void

export const ProviderLeaveContext = createContext<
  ((guard: ProviderLeaveGuard | null) => void) | null | undefined
>(undefined)
