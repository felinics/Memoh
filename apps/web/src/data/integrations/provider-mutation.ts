import { createScopedMutation, type ScopedMutationOptions } from '../sync/scoped-mutation'

export function createProviderMutation<TData, TVariables extends object>(
  options: ScopedMutationOptions<TData, TVariables>,
) {
  return createScopedMutation<TData, TVariables>({
    networkMode: 'always',
    gcTime: 0,
    ...options,
  })
}
