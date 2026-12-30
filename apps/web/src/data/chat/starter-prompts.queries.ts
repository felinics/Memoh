import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  getBotsByBotIdStarterPrompts,
  postBotsByBotIdStarterPromptsRefresh,
  type BotsBot,
  type HandlersStarterPrompt,
  type HandlersStarterPromptsResponse,
} from '@memohai/sdk'
import { readTabScopedJson, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { currentWorkspaceSessionKey, useWorkspaceSessionKey } from '../account/workspace-session'
import { canStartWebChat } from '../bots/permissions'
import { registerTeamSwitchHook, TAB_STARTER_PROMPTS_KEY } from '../sync/auth-session'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { dataPlaneTeamHeaders, getCurrentTeamId, hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { apiErrorStatus } from '../transport/errors'

interface PromptSet { readonly hash: string; readonly items: readonly HandlersStarterPrompt[] }
interface TabPrompts extends PromptSet { scope: string; botId: string; locale: string }

function resolvePrompts(data: HandlersStarterPromptsResponse, known?: PromptSet): PromptSet | null {
  if (typeof data?.hash !== 'string' || !data.hash.trim()) return null
  if (data.unchanged === true) return known?.hash === data.hash ? known : null
  if (!Array.isArray(data.items)) return null
  const items: HandlersStarterPrompt[] = []
  for (const item of data.items) {
    const title = typeof item?.title === 'string' ? item.title.trim() : ''
    const prompt = typeof item?.prompt === 'string' ? item.prompt.trim() : ''
    if (title && prompt && !items.some((entry) => entry.prompt === prompt || entry.title === title)) {
      items.push({ title, prompt })
      if (items.length === 4) break
    }
  }
  return items.length ? { hash: data.hash, items } : null
}

export function forgetStarterPrompts() {
  safeSessionRemove(TAB_STARTER_PROMPTS_KEY)
}

registerTeamSwitchHook('starter-prompts', ({ previousTeamId }) => {
  if (previousTeamId) forgetStarterPrompts()
})

export function reconcileStarterPrompts(bots: readonly BotsBot[], teamId = getCurrentTeamId()) {
  if (teamId !== getCurrentTeamId()) return
  const prior = readTabScopedJson<TabPrompts | null>(TAB_STARTER_PROMPTS_KEY, null)
  if (!prior) return
  const bot = bots.find((item) => item.id === prior.botId)
  if (prior.scope !== currentWorkspaceSessionKey() || !bot?.is_active || bot.status !== 'ready'
    || !canStartWebChat(bot.current_user_permissions)) {
    forgetStarterPrompts()
  }
}

function readStarterPrompts(scope: string, botId: string, locale: string): PromptSet | undefined {
  const prior = readTabScopedJson<TabPrompts | null>(TAB_STARTER_PROMPTS_KEY, null)
  if (!prior || prior.scope !== scope || prior.botId !== botId || prior.locale !== locale) return
  return typeof prior.hash === 'string' && Array.isArray(prior.items) && prior.items.length
    ? { hash: prior.hash, items: prior.items }
    : undefined
}

export function useStarterPrompts(botId: string, locale: string, teamId: string | undefined, enabled: boolean) {
  const scope = useWorkspaceSessionKey()
  const { teamId: activeTeam } = useCurrentTeamId()
  const team = teamId ?? activeTeam
  const client = useQueryClient()
  const queryKey = [QUERY_KEY_HEADS.botStarterPrompts, team, botId, scope, locale] as const
  const allowed = enabled && Boolean(scope && botId) && team === activeTeam && hasWorkspaceScope(team)
  const remember = (next: PromptSet) =>
    safeSessionSet(TAB_STARTER_PROMPTS_KEY, JSON.stringify({ scope, botId, locale, ...next }))

  const query = useQuery({
    queryKey,
    enabled: allowed,
    queryFn: async ({ signal }) => {
      const known = client.getQueryData<PromptSet | null>(queryKey) ?? readStarterPrompts(scope, botId, locale)
      try {
        const { data } = await getBotsByBotIdStarterPrompts({
          path: { bot_id: botId }, query: { locale, known_hash: known?.hash }, headers: dataPlaneTeamHeaders(team), signal, throwOnError: true,
        })
        const next = resolvePrompts(data, known)
        if (!next) {
          forgetStarterPrompts()
          return null
        }
        remember(next)
        return next
      } catch (error) {
        const status = apiErrorStatus(error)
        if (status === 401 || status === 403 || status === 404) forgetStarterPrompts()
        throw error
      }
    },
    staleTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    retry: false,
  })
  const items = allowed && query.isSuccess ? query.data?.items : undefined

  async function refresh(signal: AbortSignal, current: () => boolean) {
    if (!items?.length || signal.aborted || !current()) return false
    const avoid = items.map((item) => item.prompt)
    try {
      const { data } = await postBotsByBotIdStarterPromptsRefresh({
        path: { bot_id: botId }, body: { locale, avoid }, headers: dataPlaneTeamHeaders(team), signal, throwOnError: true,
      })
      const next = resolvePrompts(data)
      if (!next || signal.aborted || !current()) return false
      remember(next)
      client.setQueryData(queryKey, next)
      return true
    } catch (error) {
      const status = apiErrorStatus(error)
      if (status === 401 || status === 403 || status === 404) throw error
      return false
    }
  }

  return { items, refresh }
}
