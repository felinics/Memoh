export type TargetSource = 'url' | 'command' | 'agent'

export interface TargetInvocation {
  readonly target: string
  readonly params?: Readonly<Record<string, string>>
  readonly source?: TargetSource
}

export type TargetGateLevel = 'public' | 'auth' | 'team' | 'admin' | 'bot'

export type TargetKind = 'navigate' | 'focus' | 'open'

export type TargetSafety = 'readonly' | 'confirm-required'

export interface TargetDomainEntry {
  readonly prefix: string
  readonly hostRoute?: string
  readonly missingParamTarget?: string
  readonly hostHash?: string
  readonly params?: readonly string[]
  readonly gate?: TargetGateLevel
  readonly kind: TargetKind
  readonly safety: TargetSafety
  readonly description?: string
}

export type TargetMovedRules = Readonly<Record<string, string>>

export interface TargetManifest {
  readonly domains: readonly TargetDomainEntry[]
  readonly moved: TargetMovedRules
}

export type TargetGateStatus = 'allowed' | 'forbidden' | 'unavailable'

export type TargetOutcome =
  | { readonly status: 'resolved'; readonly focusKey: string }
  | { readonly status: 'forbidden'; readonly focusKey: null }
  | { readonly status: 'fallback'; readonly focusKey: string | null }
