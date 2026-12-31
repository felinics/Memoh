import { setEditionRuntime } from '@/infra/edition-runtime'
import { ossEdition } from './oss'
import type { Edition } from './types'

export type {
  Edition,
  EditionAuthProvider,
  EditionRouteDefinition,
} from './types'

export let activeEdition: Edition = ossEdition

export function setActiveEdition(edition: Edition): void {
  activeEdition = edition
  setEditionRuntime(edition.runtime)
}
