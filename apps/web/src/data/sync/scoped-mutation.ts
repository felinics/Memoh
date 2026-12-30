import { useMutation, useQueryClient, type MutationFunctionContext, type QueryClient } from '@tanstack/react-query'
import { getAuthRequestVersion } from './auth-session'
import { CURRENT_USER_QUERY_KEY } from './query-keys'
import { dataPlaneTeamHeaders, getCurrentTeamId } from '../transport/client'
import { PlatformApiError, shouldPreserveIdempotencyKeyOnError } from '../transport/errors'

export interface ScopedMutationMeta {
  teamId?: string
  idempotencyKey?: string
  expectedRevision?: string
}

export interface ScopedMutationContext {
  capturedTeamId: string
  idempotencyKey?: string
  expectedRevision?: string
  dataPlaneHeaders: Record<string, string> | undefined
  controlPlaneHeaders: Record<string, string>
  isCurrentTeam: () => boolean
}

export interface ScopedMutationOptions<TData, TVariables> {
  mutationKey?: readonly unknown[]
  networkMode?: 'online' | 'always'
  gcTime?: number
  resolveMeta?: (variables: TVariables) => ScopedMutationMeta
  mutationFn: (variables: TVariables, context: ScopedMutationContext) => Promise<TData>
  onCacheWrite?: (queryClient: QueryClient, data: TData, variables: TVariables, context: ScopedMutationContext) => void
  onUiSuccess?: (data: TData, variables: TVariables, context: ScopedMutationContext) => void
  onError?: (
    error: unknown,
    variables: TVariables,
    context: ScopedMutationContext & { preserveIdempotencyKey: boolean },
  ) => void
  invalidateKeys?: (
    capturedTeamId: string,
    data: TData | undefined,
    variables: TVariables,
    error: unknown,
  ) => readonly (readonly unknown[])[]
  afterSettled?: (queryClient: QueryClient, capturedTeamId: string) => void
}

export function createScopedMutation<TData, TVariables = void>(
  options: ScopedMutationOptions<TData, TVariables>,
) {
  // TanStack shares an execution context between onMutate and mutationFn,
  // including an offline pause. Inputs can be primitives or reused concurrently.
  const submissions = new WeakMap<MutationFunctionContext, {
    context: ScopedMutationContext
    activeTeam: string
    sameAccount: () => boolean
  }>()

  return function useScopedMutation() {
    const queryClient = useQueryClient()
    return useMutation<TData, unknown, TVariables, ScopedMutationContext>({
      mutationKey: options.mutationKey,
      // An interactive confirmation (deletion, permissions) must
      // fail promptly offline, never run for the first time on reconnect.
      // Background sync can opt into TanStack's paused queue explicitly.
      networkMode: options.networkMode ?? 'always',
      gcTime: options.gcTime,
      onMutate: (variables, execution) => {
        const activeTeam = getCurrentTeamId()
        const version = getAuthRequestVersion()
        const actor = () => queryClient.getQueryData<{ id?: string }>(CURRENT_USER_QUERY_KEY)?.id
        const userId = actor()
        const sameAccount = () => version === getAuthRequestVersion() && actor() === userId
        const meta = options.resolveMeta?.(variables) ?? {}
        const capturedTeamId = (meta.teamId ?? activeTeam).trim()
        const controlPlaneHeaders = dataPlaneTeamHeaders(capturedTeamId) ?? {}
        const context: ScopedMutationContext = {
          capturedTeamId,
          idempotencyKey: meta.idempotencyKey,
          expectedRevision: meta.expectedRevision,
          dataPlaneHeaders: dataPlaneTeamHeaders(capturedTeamId),
          controlPlaneHeaders,
          isCurrentTeam: () => sameAccount() && getCurrentTeamId() === capturedTeamId,
        }
        submissions.set(execution, { context, activeTeam, sameAccount })
        return context
      },
      mutationFn: async (variables, execution) => {
        const submission = submissions.get(execution)
        if (!submission?.sameAccount() || submission.activeTeam !== getCurrentTeamId()) {
          throw new PlatformApiError(409, 'Workspace context changed')
        }
        return options.mutationFn(variables, submission.context)
      },
      onSuccess: (data, variables, context, execution) => {
        if (!context || !submissions.get(execution)?.sameAccount()) return
        options.onCacheWrite?.(queryClient, data, variables, context)
        if (context.isCurrentTeam()) {
          options.onUiSuccess?.(data, variables, context)
        }
      },
      onError: (error, variables, context, execution) => {
        if (!context || !submissions.get(execution)?.sameAccount()) return
        options.onError?.(error, variables, {
          ...context,
          preserveIdempotencyKey: shouldPreserveIdempotencyKeyOnError(error),
        })
      },
      onSettled: (data, error, variables, context, execution) => {
        if (!context || !submissions.get(execution)?.sameAccount()) return
        options.afterSettled?.(queryClient, context.capturedTeamId)
        if (!options.invalidateKeys) return
        const keys = options.invalidateKeys(context.capturedTeamId, data, variables, error)
        if (keys.length === 0) return
        void Promise.allSettled(
          keys.map((queryKey) => queryClient.invalidateQueries({ queryKey })),
        )
      },
    })
  }
}
