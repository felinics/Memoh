import type { MouseEvent, ReactNode } from 'react'
import { buildTargetHref, type TargetSource } from '@memohai/core/targets'
import { cn } from '@memohai/ui'
import { getPublicOrigin } from '@/data'
import { buildSessionPath } from '@/shared/routing/bot-route'
import { useTargetOrchestrator } from './context'

export interface TargetLinkProps {
  readonly targetKey: string
  readonly source?: TargetSource
  readonly params?: Readonly<Record<string, string>>
  readonly children: ReactNode
  readonly className?: string
  readonly variant?: 'inline' | 'action'
  readonly disabled?: boolean
  readonly title?: string
  readonly onBeforeNavigate?: () => void
  readonly onClick?: () => void
  readonly onFallbackClick?: () => void
}

const VARIANT_CLASSES: Record<'inline' | 'action', string> = {
  inline:
    'inline cursor-pointer rounded-[3px] font-medium text-accent underline decoration-accent/45 underline-offset-[3px] transition-colors hover:decoration-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-1',
  action:
    'inline-flex cursor-pointer items-center gap-0.5 rounded-[3px] font-medium text-accent underline-offset-2 transition-colors hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-1',
}

/**
 * Clickable inline or action hyperlink that invokes a UI target through `TargetOrchestrator`.
 */
export function TargetLink({
  targetKey,
  source,
  params,
  children,
  className,
  variant = 'inline',
  disabled = false,
  title,
  onBeforeNavigate,
  onClick,
  onFallbackClick,
}: TargetLinkProps) {
  const orchestrator = useTargetOrchestrator()
  const canInvoke = Boolean(orchestrator) || Boolean(onClick) || Boolean(onFallbackClick)

  if (!canInvoke || disabled) {
    return <span className={className}>{children}</span>
  }

  function handleClick(event: MouseEvent<HTMLButtonElement | HTMLAnchorElement>) {
    if (event.currentTarget.tagName === 'A') {
      if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
      event.preventDefault()
    }
    event.stopPropagation()
    onBeforeNavigate?.()
    if (onClick) {
      onClick()
      return
    }
    if (orchestrator) {
      orchestrator.invokeTarget({
        target: targetKey,
        ...(source ? { source } : {}),
        ...(params ? { params } : {}),
      })
      return
    }
    onFallbackClick?.()
  }

  // Keep a real destination for copying and opening in another tab. In
  // this tab the orchestrator can focus the control without losing the chat.
  if (source === 'agent' && orchestrator) {
    const path = params?.handle ? buildSessionPath(params.handle) : '/'
    return (
      <a
        href={buildTargetHref(getPublicOrigin(), targetKey, path)}
        title={title}
        onClick={handleClick}
        className={cn(VARIANT_CLASSES[variant], className)}
      >
        {children}
      </a>
    )
  }

  return (
    <button
      type="button"
      title={title}
      onClick={handleClick}
      className={cn(VARIANT_CLASSES[variant], className)}
    >
      {children}
    </button>
  )
}

export interface TargetLinkMatchRule {
  readonly phrase: string
  readonly target: string
  readonly params?: Readonly<Record<string, string>>
  readonly onBeforeNavigate?: () => void
  readonly onClick?: () => void
  readonly onFallbackClick?: () => void
}

interface TextSegment {
  readonly text: string
  readonly rule?: TargetLinkMatchRule
}

function findNextMatch(
  text: string,
  fromIndex: number,
  rules: readonly TargetLinkMatchRule[],
): { readonly index: number; readonly length: number; readonly rule: TargetLinkMatchRule } | null {
  const lowerText = text.toLowerCase()
  let best:
    | { readonly index: number; readonly length: number; readonly rule: TargetLinkMatchRule }
    | null = null

  for (const rule of rules) {
    const phrase = rule.phrase.trim()
    if (!phrase) continue
    const idx = lowerText.indexOf(phrase.toLowerCase(), fromIndex)
    if (idx === -1) continue
    if (
      best === null
      || idx < best.index
      || (idx === best.index && phrase.length > best.length)
    ) {
      best = { index: idx, length: phrase.length, rule }
    }
  }

  return best
}

function splitTargetLinkSegments(
  text: string,
  rules: readonly TargetLinkMatchRule[],
): readonly TextSegment[] {
  if (!text || rules.length === 0) {
    return [{ text }]
  }

  const segments: TextSegment[] = []
  let cursor = 0

  while (cursor < text.length) {
    const match = findNextMatch(text, cursor, rules)
    if (!match) {
      segments.push({ text: text.slice(cursor) })
      break
    }
    if (match.index > cursor) {
      segments.push({ text: text.slice(cursor, match.index) })
    }
    segments.push({
      text: text.slice(match.index, match.index + match.length),
      rule: match.rule,
    })
    cursor = match.index + match.length
  }

  return segments
}

export function hasInlineTargetLinkMatch(
  text: string,
  rules: readonly TargetLinkMatchRule[],
): boolean {
  return findNextMatch(text, 0, rules) !== null
}

export interface TargetLinkedTextProps {
  readonly text: string
  readonly rules: readonly TargetLinkMatchRule[]
  readonly linkClassName?: string
}

/**
 * Renders plain copy while turning matching configuration/destination phrases into clickable `<TargetLink>` elements.
 */
export function TargetLinkedText({ text, rules, linkClassName }: TargetLinkedTextProps) {
  const segments = splitTargetLinkSegments(text, rules)
  if (segments.length === 1 && !segments[0]?.rule) {
    return text
  }

  return (
    <>
      {segments.map((segment, index) => {
        if (!segment.rule) {
          return <span key={index}>{segment.text}</span>
        }
        const { rule } = segment
        return (
          <TargetLink
            key={`${index}:${rule.target}`}
            targetKey={rule.target}
            params={rule.params}
            className={linkClassName}
            onBeforeNavigate={rule.onBeforeNavigate}
            onClick={rule.onClick}
          >
            {segment.text}
          </TargetLink>
        )
      })}
    </>
  )
}
