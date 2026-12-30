import { useBotSettingsQuery, useUpsertBotSettingsMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function useBotPreferences(botId: string, teamId?: string, enabled = true) {
  const m = useMessages()
  const query = useBotSettingsQuery(botId, undefined, { teamId, enabled })
  const upsert = useUpsertBotSettingsMutation()

  function save(body: Parameters<typeof upsert.mutate>[0]['body']) {
    void upsert.mutateAsync({ botId, teamId, body })
      .catch(error => toastApiError(error, m.common_saveFailed()))
  }

  return {
    query,
    settings: query.data,
    disabled: query.isPending || query.isError || upsert.isPending,
    save,
  }
}

export type BotPreferences = ReturnType<typeof useBotPreferences>
