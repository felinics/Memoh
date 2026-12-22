import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { deleteUsersById, getUsers, postUsers, putUsersById, type AccountsAccount } from '@memohai/sdk'
import { useCurrentUserQuery } from './auth.queries'

export type UserAccount = AccountsAccount

type UserChange =
  | { action: 'create'; body: { username: string; password: string; email?: string; display_name?: string; role: 'admin' | 'member'; is_active: boolean } }
  | { action: 'status'; id: string; role: 'admin' | 'member'; active: boolean }
  | { action: 'remove'; id: string }

export function useUserManagement() {
  const client = useQueryClient()
  const { data: actor } = useCurrentUserQuery({ enabled: false })
  const allowed = Boolean(actor?.id && actor.role === 'admin')
  const queryKey = ['accounts', actor?.id] as const
  const accounts = useQuery({
    queryKey,
    enabled: allowed,
    gcTime: 0,
    queryFn: async ({ signal }) => (await getUsers({ signal, throwOnError: true })).data.items ?? [],
  })
  const change = useMutation({
    gcTime: 0,
    retry: false,
    mutationFn: async (input: UserChange) => {
      if (!allowed || ('id' in input && (!input.id || actor?.id === input.id))) throw new Error('Invalid account')
      if (input.action === 'create') {
        await postUsers({ body: input.body, throwOnError: true })
      } else if (input.action === 'status') {
        await putUsersById({ path: { id: input.id }, body: { role: input.role, is_active: input.active }, throwOnError: true })
      } else {
        await deleteUsersById({ path: { id: input.id }, throwOnError: true })
      }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  return { accounts, change, allowed, actor }
}
