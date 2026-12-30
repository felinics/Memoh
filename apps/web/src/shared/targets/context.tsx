import { createContext, useContext, type ReactNode } from 'react'
import type { TargetInvocation } from '@memohai/core/targets'

export interface TargetOrchestratorContextValue {
  readonly activeInvocation: TargetInvocation | null
  readonly activeTarget: string | null
  invokeTarget: (invocation: TargetInvocation) => void
  readonly needsBotContext: boolean
  notifyTargetPresented: (target: string) => void
}

let activeTargetInvoker: ((invocation: TargetInvocation) => void) | null = null

export function registerTargetInvoker(
  invoker: (invocation: TargetInvocation) => void,
): () => void {
  activeTargetInvoker = invoker
  return () => {
    if (activeTargetInvoker === invoker) {
      activeTargetInvoker = null
    }
  }
}

export function hasActiveTargetInvoker(): boolean {
  return activeTargetInvoker !== null
}

export function invokeRegisteredTarget(invocation: TargetInvocation): boolean {
  if (!activeTargetInvoker) return false
  activeTargetInvoker(invocation)
  return true
}

export const TargetOrchestratorContext = createContext<TargetOrchestratorContextValue | null>(null)

export function TargetOrchestratorProvider({
  value,
  children,
}: {
  readonly value: TargetOrchestratorContextValue
  readonly children: ReactNode
}) {
  return (
    <TargetOrchestratorContext.Provider value={value}>
      {children}
    </TargetOrchestratorContext.Provider>
  )
}

export function useTargetOrchestrator(): TargetOrchestratorContextValue | null {
  return useContext(TargetOrchestratorContext)
}
