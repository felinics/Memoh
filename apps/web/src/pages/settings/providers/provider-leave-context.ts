import { createContext } from 'react'

// A retained editor must stop guarding navigation as soon as its overlay closes.
export const ProviderLeaveContext = createContext(true)
