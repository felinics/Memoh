import { registerDataEditionExtensions } from '@/data/edition-extensions'
import { ossEdition } from './oss'
import type { Edition } from './types'

export type {
  Edition,
  EditionAuthProvider,
  EditionRouteDefinition,
  EditionSettingsNavItem,
  EditionSlotMap,
  UserAccountMenuItem,
} from './types'

const editions = import.meta.glob<Edition>(['./*/index.ts', '!./oss/index.ts'], { eager: true, import: 'default' })
const configured = import.meta.env.VITE_EDITION?.trim().toLowerCase()
export const activeEdition: Edition = configured === 'oss' ? ossEdition : Object.values(editions).find(edition => !configured || edition.id === configured) ?? Object.values(editions)[0] ?? ossEdition
registerDataEditionExtensions(activeEdition.extensions ?? {})
activeEdition.register?.()
