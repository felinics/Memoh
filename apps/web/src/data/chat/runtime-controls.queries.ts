import type { HandlersRuntimeCommandResponse, TurnRuntimeCommand, TurnRuntimeMode } from '@memohai/sdk'

export type SessionCommand = TurnRuntimeCommand & { name: string; kind: NonNullable<TurnRuntimeCommand['kind']> }
export type SessionCommandResult = HandlersRuntimeCommandResponse
export type SessionRuntimeMode = TurnRuntimeMode
