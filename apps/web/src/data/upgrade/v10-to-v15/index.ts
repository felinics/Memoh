import { stageV10DraftBot } from './chat-selection'
import { stageV10Drafts } from './composer-drafts'
import { stageV10Workspace } from './workspace'

export {
  claimV10Draft,
  usePendingV10Draft,
  type PendingV10Draft,
  type UsePendingV10DraftOptions,
} from './composer-drafts'

// Capture 1.0 workspace ownership before sign-in or team restoration replaces it.
export function stageV10Upgrade() {
  stageV10Workspace()
  stageV10Drafts()
  stageV10DraftBot()
}
