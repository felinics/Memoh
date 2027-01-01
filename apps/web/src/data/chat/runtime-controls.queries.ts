import type { TurnRuntimeCommand } from '@memohai/sdk'

export type SessionCommand = TurnRuntimeCommand & { name: string; kind: NonNullable<TurnRuntimeCommand['kind']> }
