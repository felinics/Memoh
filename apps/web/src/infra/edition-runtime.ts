import type { ComponentType, SVGProps } from 'react'
import type { Messages } from './i18n'

type ChannelIcon = ComponentType<SVGProps<SVGSVGElement> & { size?: string | number }>

// The host supplies these options before the application and its routes load.
export interface EditionRuntime {
  readonly privateQueryHeads?: ReadonlySet<string>
  readonly clearUserStorage?: (preservePendingAuthFlow: boolean) => void
  readonly formatError?: (code: string, messages: Messages) => string | undefined
  readonly channelIcons?: Readonly<Record<string, ChannelIcon>>
  readonly usageTargets?: { balance: string; overage: string }
}

export let editionRuntime: EditionRuntime = {}

export function setEditionRuntime(runtime: EditionRuntime = {}): void {
  editionRuntime = runtime
}
