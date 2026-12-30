import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  getNetworkMeta,
  getBotsByBotIdNetworkNodes,
  getBotsByBotIdNetworkStatus,
  postBotsByBotIdNetworkActionsByActionId,
  type NetworkConfigField,
  type NetworkOverlayState,
} from '@memohai/sdk'
import { botKeys } from './bots.queries'

export type NetworkField = NetworkConfigField
export type NetworkState = NetworkOverlayState

export function useBotNetwork(botId: string, enabled: boolean, provider: string) {
  const client = useQueryClient()
  const path = { bot_id: botId }
  const key = [...botKeys.detail('', botId), 'network']
  const meta = useQuery({
    queryKey: ['network-meta'], enabled,
    queryFn: async ({ signal }) => (await getNetworkMeta({ signal, throwOnError: true })).data,
  })
  const descriptor = meta.data?.find(item => item.kind === provider)
  const status = useQuery({
    queryKey: [...key, 'status'], enabled: enabled && Boolean(provider),
    queryFn: async ({ signal }) => (await getBotsByBotIdNetworkStatus({ path, signal, throwOnError: true })).data,
    refetchInterval: query => ['starting', 'needs_login', 'stopped'].includes(query.state.data?.state ?? '') ? 5000 : false,
    gcTime: 0,
  })
  const nodes = useQuery({
    queryKey: [...key, 'nodes', provider], enabled: enabled && descriptor?.capabilities.exit_node === true,
    queryFn: async ({ signal }) => (await getBotsByBotIdNetworkNodes({ path, signal, throwOnError: true })).data,
  })
  const refresh = () => client.invalidateQueries({ queryKey: key })
  const logout = useMutation({
    mutationFn: () => postBotsByBotIdNetworkActionsByActionId({ path: { ...path, action_id: 'logout' }, body: {}, throwOnError: true }),
    onSettled: refresh,
  })
  return { meta, status, nodes, logout, refresh }
}
