import { validateBotAvatarConfig, type BotAvatarConfig } from '@memohai/ui'

export interface OnboardingDraft {
  readonly newBotMode?: boolean
  readonly botName?: string
  readonly botAvatar?: BotAvatarConfig
  readonly selectedModelId?: string
  readonly modelTouched?: boolean
  readonly createdBot?: { readonly id: string } | null
}

export function readOnboardingDraft(raw: unknown): OnboardingDraft {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return {}
  const draft = raw as OnboardingDraft
  const bot = draft.createdBot
  return {
    newBotMode: draft.newBotMode === true,
    botName: typeof draft.botName === 'string' ? draft.botName : undefined,
    selectedModelId: typeof draft.selectedModelId === 'string' ? draft.selectedModelId : undefined,
    modelTouched: draft.modelTouched === true,
    botAvatar: validateBotAvatarConfig(draft.botAvatar) ?? undefined,
    createdBot: bot && typeof bot.id === 'string' && bot.id.trim() ? { id: bot.id } : null,
  }
}
