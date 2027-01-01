// The host supplies these options before the application and its routes load.
export interface EditionRuntime {
  readonly privateQueryHeads?: ReadonlySet<string>
  readonly clearUserStorage?: (preservePendingAuthFlow: boolean) => void
}

export let editionRuntime: EditionRuntime = {}

export function setEditionRuntime(runtime: EditionRuntime = {}): void {
  editionRuntime = runtime
}
