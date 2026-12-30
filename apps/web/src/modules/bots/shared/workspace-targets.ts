import { getMessages, type Messages } from '@/infra/i18n'

export interface WorkspaceTargetDisplayLike {
  readonly kind?: string
  readonly name?: string
}

export interface TargetDisplayNameOptions {
  readonly preferNativeName?: boolean
  readonly m?: Messages
}

export function targetDisplayName(
  target: WorkspaceTargetDisplayLike,
  options: TargetDisplayNameOptions = {},
): string {
  const m = options.m ?? getMessages()
  if (target.kind === 'native' && !options.preferNativeName) {
    return m.bots_remoteRuntime_nativeWorkspace()
  }
  const name = (target.name ?? '').trim()
  if (name) return name
  if (target.kind === 'remote') {
    return options.preferNativeName
      ? m.bots_folders_targetRemote()
      : m.bots_remoteRuntime_unknownComputer()
  }
  return options.preferNativeName
    ? m.bots_folders_targetNative()
    : m.bots_remoteRuntime_nativeWorkspace()
}
