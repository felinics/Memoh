import { createContext, useContext, type ReactNode } from 'react'

export type UiTargetGateStatus = 'allowed' | 'forbidden' | 'unavailable'

export interface TargetHostValue {
  readonly activeTarget: string | null
  readonly highlightedTarget: string | null
  readonly targetHref?: (key: string) => string
  registerElement: (fullKey: string, element: HTMLElement, kind?: 'page') => () => void
  registerPendingBarrier?: (scopePrefix: string, token: string) => () => void
  reportGate?: (fullKey: string, status: UiTargetGateStatus) => () => void
}

const TargetScopeContext = createContext<string>('')
const TargetHostContext = createContext<TargetHostValue | null>(null)

export function joinScopePrefix(parent: string, child: string): string {
  const cleanParent = parent.trim().replace(/^\.+|\.+$/g, '')
  const cleanChild = child.trim().replace(/^\.+|\.+$/g, '')
  if (!cleanParent) return cleanChild
  if (!cleanChild) return cleanParent
  return `${cleanParent}.${cleanChild}`
}

export interface TargetScopeProps {
  readonly prefix: string
  readonly children: ReactNode
}

export function TargetScope({ prefix, children }: TargetScopeProps) {
  const parentPrefix = useContext(TargetScopeContext)
  const fullPrefix = joinScopePrefix(parentPrefix, prefix)
  return (
    <TargetScopeContext.Provider value={fullPrefix}>
      {children}
    </TargetScopeContext.Provider>
  )
}

export function useTargetScopePrefix(): string {
  return useContext(TargetScopeContext)
}

export interface TargetHostProviderProps {
  readonly value: TargetHostValue
  readonly children: ReactNode
}

export function TargetHostProvider({ value, children }: TargetHostProviderProps) {
  return (
    <TargetHostContext.Provider value={value}>
      {children}
    </TargetHostContext.Provider>
  )
}

export function useTargetHost(): TargetHostValue | null {
  return useContext(TargetHostContext)
}
