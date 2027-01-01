import type { MouseEvent, ReactNode } from 'react'
import { buildTargetHref } from '@memohai/core/targets'
import { getPublicOrigin } from '@/data'
import { buildSessionPath } from '@/shared/routing/bot-route'
import { useTargetOrchestrator } from './context'

export interface TargetLinkProps {
  readonly targetKey: string
  readonly params?: Readonly<Record<string, string>>
  readonly children: ReactNode
}

/** Link in an assistant reply that opens a UI target through `TargetOrchestrator`. */
export function TargetLink({ targetKey, params, children }: TargetLinkProps) {
  const orchestrator = useTargetOrchestrator()
  if (!orchestrator) return <span>{children}</span>

  const { invokeTarget } = orchestrator
  function handleClick(event: MouseEvent<HTMLAnchorElement>) {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
    event.preventDefault()
    event.stopPropagation()
    invokeTarget({ target: targetKey, source: 'agent', ...(params ? { params } : {}) })
  }

  // Keep a real destination for copying and opening in another tab. In
  // this tab the orchestrator can focus the control without losing the chat.
  const path = params?.handle ? buildSessionPath(params.handle) : '/'
  return (
    <a
      href={buildTargetHref(getPublicOrigin(), targetKey, path)}
      onClick={handleClick}
      className="inline cursor-pointer rounded-[3px] font-medium text-accent underline decoration-accent/45 underline-offset-[3px] transition-colors hover:decoration-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-1"
    >
      {children}
    </a>
  )
}
