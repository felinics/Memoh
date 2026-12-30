import { useQuery, type QueryClient } from '@tanstack/react-query'
import {
  deleteFetchProvidersById,
  deleteProvidersById,
  deleteSearchProvidersById,
  getFetchProviders,
  getFetchProvidersById,
  getFetchProvidersMeta,
  getSearchProviders,
  getSearchProvidersById,
  getSearchProvidersMeta,
  getSpeechModels,
  getSpeechModelsById,
  getSpeechModelsByIdCapabilities,
  getSpeechProviders,
  getSpeechProvidersById,
  getSpeechProvidersByIdModels,
  getSpeechProvidersMeta,
  getTranscriptionModels,
  getTranscriptionModelsById,
  getTranscriptionModelsByIdCapabilities,
  getTranscriptionProviders,
  getTranscriptionProvidersById,
  getTranscriptionProvidersByIdModels,
  getTranscriptionProvidersMeta,
  getVideoModels,
  getVideoModelsById,
  getVideoProviders,
  getVideoProvidersById,
  getVideoProvidersByIdModels,
  getVideoProvidersMeta,
  postFetchProviders,
  postProvidersFromTemplate,
  postSearchProviders,
  postSpeechModelsByIdTest,
  postSpeechProvidersByIdImportModels,
  postTranscriptionModelsByIdTest,
  postTranscriptionProvidersByIdImportModels,
  postVideoProvidersByIdImportModels,
  putFetchProvidersById,
  putProvidersById,
  putSearchProvidersById,
  putSpeechModelsById,
  putTranscriptionModelsById,
  putVideoModelsById,
  type PostFetchProvidersData,
  type PostProvidersFromTemplateData,
  type PostSearchProvidersData,
  type PostSpeechModelsByIdTestData,
  type PostSpeechProvidersByIdImportModelsData,
  type PostTranscriptionModelsByIdTestData,
  type PostTranscriptionProvidersByIdImportModelsData,
  type PostVideoProvidersByIdImportModelsData,
  type PutFetchProvidersByIdData,
  type PutProvidersByIdData,
  type PutSearchProvidersByIdData,
  type PutSpeechModelsByIdData,
  type PutTranscriptionModelsByIdData,
  type PutVideoModelsByIdData,
} from '@memohai/sdk'
import { dataPlaneTeamHeaders, hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { QUERY_KEY_HEADS, type QueryKeyHead } from '../sync/query-keys'
import { createProviderMutation } from './provider-mutation'
import { providerList } from './provider-list'

export type CapabilityKind = 'search' | 'fetch' | 'speech' | 'transcription' | 'video'

export interface CapabilityRequestContext {
  signal?: AbortSignal
  headers?: Record<string, string>
}

export interface CapabilityBindings<
  TMeta,
  TList,
  TDetail,
  TCreateBody = never,
  TUpdateBody = never,
  TModels = never,
  TModelDetail = never,
  TModelUpdateBody = never,
  TModelCapabilities = never,
  TImportBody = never,
  TTestBody = never,
  TTestResult = unknown,
> {
  listHead: QueryKeyHead
  metaHead: QueryKeyHead
  getMeta: (ctx: CapabilityRequestContext) => Promise<TMeta>
  list: (ctx: CapabilityRequestContext) => Promise<TList>
  getById: (id: string, ctx: CapabilityRequestContext) => Promise<TDetail>
  create?: (body: TCreateBody, ctx: CapabilityRequestContext) => Promise<unknown>
  update?: (id: string, body: TUpdateBody, ctx: CapabilityRequestContext) => Promise<unknown>
  remove?: (id: string, ctx: CapabilityRequestContext) => Promise<unknown>
  listModels?: (ctx: CapabilityRequestContext) => Promise<TModels>
  listProviderModels?: (id: string, ctx: CapabilityRequestContext) => Promise<unknown>
  getModelById?: (id: string, ctx: CapabilityRequestContext) => Promise<TModelDetail>
  updateModel?: (id: string, body: TModelUpdateBody, ctx: CapabilityRequestContext) => Promise<unknown>
  getModelCapabilities?: (id: string, ctx: CapabilityRequestContext) => Promise<TModelCapabilities>
  importModels?: (id: string, body: TImportBody, ctx: CapabilityRequestContext) => Promise<unknown>
  testModel?: (id: string, body: TTestBody, ctx: CapabilityRequestContext) => Promise<TTestResult>
}

export function createCapabilityProviderQueries<
  TMeta,
  TList,
  TDetail,
  TCreateBody = never,
  TUpdateBody = never,
  TModels = never,
  TModelDetail = never,
  TModelUpdateBody = never,
  TModelCapabilities = never,
  TImportBody = never,
  TTestBody = never,
  TTestResult = unknown,
>(
  kind: CapabilityKind,
  bindings: CapabilityBindings<
    TMeta,
    TList,
    TDetail,
    TCreateBody,
    TUpdateBody,
    TModels,
    TModelDetail,
    TModelUpdateBody,
    TModelCapabilities,
    TImportBody,
    TTestBody,
    TTestResult
  >,
) {
  const keys = {
    all: [bindings.listHead] as const,
    meta: (teamId: string) => [bindings.metaHead, teamId] as const,
    list: (teamId: string) => [bindings.listHead, teamId, 'list'] as const,
    detail: (teamId: string, id: string) => [bindings.listHead, teamId, 'detail', id] as const,
    models: (teamId: string) => [bindings.listHead, teamId, 'models'] as const,
    providerModels: (teamId: string, id: string) =>
      [bindings.listHead, teamId, 'provider-models', id] as const,
    modelDetail: (teamId: string, id: string) =>
      [bindings.listHead, teamId, 'model-detail', id] as const,
    modelCapabilities: (teamId: string, id: string) =>
      [bindings.listHead, teamId, 'model-capabilities', id] as const,
  }

  function useMetaQuery(options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.meta(teamId),
      queryFn: ({ signal }) => bindings.getMeta({ signal, headers: dataPlaneTeamHeaders(teamId) }).then(rows => providerList(rows, 'provider')),
      enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
      staleTime: 5 * 60_000,
    })
  }

  function useListQuery(options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.list(teamId),
      queryFn: ({ signal }) => bindings.list({ signal, headers: dataPlaneTeamHeaders(teamId) }).then(providerList),
      enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    })
  }

  function useDetailQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.detail(teamId, id),
      queryFn: ({ signal }) =>
        bindings.getById(id, { signal, headers: dataPlaneTeamHeaders(teamId) }),
      enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
    })
  }

  function useModelsQuery(options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.models(teamId),
      queryFn: ({ signal }) => {
        if (!bindings.listModels) throw new Error(`${kind} does not expose models`)
        return bindings.listModels({ signal, headers: dataPlaneTeamHeaders(teamId) }).then(providerList)
      },
      enabled: Boolean(bindings.listModels) && (options.enabled ?? true) && hasWorkspaceScope(teamId),
    })
  }

  function useProviderModelsQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.providerModels(teamId, id),
      queryFn: ({ signal }) => {
        if (!bindings.listProviderModels) throw new Error(`${kind} does not expose provider models`)
        return bindings.listProviderModels(id, { signal, headers: dataPlaneTeamHeaders(teamId) }).then(providerList)
      },
      enabled: Boolean(bindings.listProviderModels) && (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
    })
  }

  function useModelDetailQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.modelDetail(teamId, id),
      queryFn: ({ signal }) => {
        if (!bindings.getModelById) throw new Error(`${kind} does not expose model detail`)
        return bindings.getModelById(id, { signal, headers: dataPlaneTeamHeaders(teamId) })
      },
      enabled: Boolean(bindings.getModelById) && (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
    })
  }

  function useModelCapabilitiesQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
    const { teamId: activeTeamId } = useCurrentTeamId()
    const teamId = options.teamId ?? activeTeamId
    return useQuery({
      queryKey: keys.modelCapabilities(teamId, id),
      queryFn: ({ signal }) => {
        if (!bindings.getModelCapabilities) throw new Error(`${kind} does not expose model capabilities`)
        return bindings.getModelCapabilities(id, { signal, headers: dataPlaneTeamHeaders(teamId) })
      },
      enabled: Boolean(bindings.getModelCapabilities) && (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
    })
  }

  const useCreateMutation = createProviderMutation<unknown, { body: TCreateBody; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ body }, ctx) => {
      if (!bindings.create) throw new Error(`${kind} does not support create`)
      return bindings.create(body, { headers: ctx.dataPlaneHeaders })
    },
    invalidateKeys: (teamId) => [
      keys.list(teamId),
      [QUERY_KEY_HEADS.providers, 'list', teamId] as const,
      [QUERY_KEY_HEADS.providerTemplates, teamId] as const,
    ],
  })

  const useUpdateMutation = createProviderMutation<unknown, { id: string; body: TUpdateBody; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ id, body }, ctx) => {
      if (!bindings.update) throw new Error(`${kind} does not support update`)
      return bindings.update(id, body, { headers: ctx.dataPlaneHeaders })
    },
    invalidateKeys: (teamId, _data, { id }) => [
      keys.list(teamId),
      keys.detail(teamId, id),
      [QUERY_KEY_HEADS.providers, 'list', teamId] as const,
      [QUERY_KEY_HEADS.providers, 'detail', teamId, id] as const,
      [QUERY_KEY_HEADS.providerTemplates, teamId] as const,
    ],
  })

  const useDeleteMutation = createProviderMutation<unknown, { id: string; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ id }, ctx) => {
      if (!bindings.remove) throw new Error(`${kind} does not support delete`)
      return bindings.remove(id, { headers: ctx.dataPlaneHeaders })
    },
    invalidateKeys: (teamId, _data, { id }) => [
      keys.list(teamId),
      keys.detail(teamId, id),
      keys.models(teamId),
      [QUERY_KEY_HEADS.providers, 'list', teamId] as const,
      [QUERY_KEY_HEADS.providerTemplates, teamId] as const,
    ],
  })

  const useImportModelsMutation = createProviderMutation<unknown, { id: string; body: TImportBody; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ id, body }, ctx) => {
      if (!bindings.importModels) throw new Error(`${kind} does not support importModels`)
      return bindings.importModels(id, body, { headers: ctx.dataPlaneHeaders })
    },
    invalidateKeys: (teamId, _data, { id }) => [
      keys.list(teamId),
      keys.models(teamId),
      keys.providerModels(teamId, id),
    ],
  })

  const useUpdateModelMutation = createProviderMutation<unknown, { id: string; body: TModelUpdateBody; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ id, body }, ctx) => {
      if (!bindings.updateModel) throw new Error(`${kind} does not support updateModel`)
      return bindings.updateModel(id, body, { headers: ctx.dataPlaneHeaders })
    },
    invalidateKeys: (teamId, _data, { id }) => [keys.models(teamId), keys.modelDetail(teamId, id)],
  })

  const useTestModelMutation = createProviderMutation<TTestResult, { id: string; body: TTestBody; teamId?: string }>({
    resolveMeta: ({ teamId }) => ({ teamId }),
    mutationFn: async ({ id, body }, ctx) => {
      if (!bindings.testModel) throw new Error(`${kind} does not support testModel`)
      return bindings.testModel(id, body, { headers: ctx.dataPlaneHeaders })
    },
  })

  function prefetchMeta(queryClient: QueryClient, teamId: string): void {
    if (!hasWorkspaceScope(teamId)) return
    void queryClient.prefetchQuery({
      queryKey: keys.meta(teamId),
      queryFn: ({ signal }) => bindings.getMeta({ signal, headers: dataPlaneTeamHeaders(teamId) }).then(rows => providerList(rows, 'provider')),
      staleTime: 5 * 60_000,
    })
  }

  function prefetchList(queryClient: QueryClient, teamId: string): void {
    if (!hasWorkspaceScope(teamId)) return
    void queryClient.prefetchQuery({
      queryKey: keys.list(teamId),
      queryFn: ({ signal }) => bindings.list({ signal, headers: dataPlaneTeamHeaders(teamId) }).then(providerList),
      staleTime: 60_000,
    })
  }

  return {
    kind,
    keys,
    prefetchMeta,
    prefetchList,
    useMetaQuery,
    useListQuery,
    useDetailQuery,
    useModelsQuery,
    useProviderModelsQuery,
    useModelDetailQuery,
    useModelCapabilitiesQuery,
    useCreateMutation,
    useUpdateMutation,
    useDeleteMutation,
    useImportModelsMutation,
    useUpdateModelMutation,
    useTestModelMutation,
  }
}

export const searchCapabilityQueries = createCapabilityProviderQueries('search', {
  listHead: QUERY_KEY_HEADS.searchProviders,
  metaHead: QUERY_KEY_HEADS.searchProvidersMeta,
  getMeta: async (ctx) => (await getSearchProvidersMeta({ ...ctx, throwOnError: true })).data,
  list: async (ctx) => (await getSearchProviders({ ...ctx, throwOnError: true })).data,
  getById: async (id, ctx) =>
    (await getSearchProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  create: async (body: PostSearchProvidersData['body'], ctx) =>
    (await postSearchProviders({ body, ...ctx, throwOnError: true })).data,
  update: async (id, body: PutSearchProvidersByIdData['body'], ctx) =>
    (await putSearchProvidersById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  remove: async (id, ctx) =>
    (await deleteSearchProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
})

export const fetchCapabilityQueries = createCapabilityProviderQueries('fetch', {
  listHead: QUERY_KEY_HEADS.fetchProviders,
  metaHead: QUERY_KEY_HEADS.fetchProvidersMeta,
  getMeta: async (ctx) => (await getFetchProvidersMeta({ ...ctx, throwOnError: true })).data,
  list: async (ctx) => (await getFetchProviders({ ...ctx, throwOnError: true })).data,
  getById: async (id, ctx) =>
    (await getFetchProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  create: async (body: PostFetchProvidersData['body'], ctx) =>
    (await postFetchProviders({ body, ...ctx, throwOnError: true })).data,
  update: async (id, body: PutFetchProvidersByIdData['body'], ctx) =>
    (await putFetchProvidersById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  remove: async (id, ctx) =>
    (await deleteFetchProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
})

export const speechCapabilityQueries = createCapabilityProviderQueries('speech', {
  listHead: QUERY_KEY_HEADS.speechProviders,
  metaHead: QUERY_KEY_HEADS.speechProvidersMeta,
  getMeta: async (ctx) => (await getSpeechProvidersMeta({ ...ctx, throwOnError: true })).data,
  list: async (ctx) => (await getSpeechProviders({ ...ctx, throwOnError: true })).data,
  getById: async (id, ctx) =>
    (await getSpeechProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  create: async (body: PostProvidersFromTemplateData['body'], ctx) =>
    (await postProvidersFromTemplate({ body, ...ctx, throwOnError: true })).data,
  update: async (id, body: PutProvidersByIdData['body'], ctx) =>
    (await putProvidersById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  remove: async (id, ctx) =>
    (await deleteProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  listModels: async (ctx) => (await getSpeechModels({ ...ctx, throwOnError: true })).data,
  listProviderModels: async (id, ctx) =>
    (await getSpeechProvidersByIdModels({ path: { id }, ...ctx, throwOnError: true })).data,
  getModelById: async (id, ctx) =>
    (await getSpeechModelsById({ path: { id }, ...ctx, throwOnError: true })).data,
  updateModel: async (id, body: PutSpeechModelsByIdData['body'], ctx) =>
    (await putSpeechModelsById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  getModelCapabilities: async (id, ctx) =>
    (await getSpeechModelsByIdCapabilities({ path: { id }, ...ctx, throwOnError: true })).data,
  importModels: async (id, body: PostSpeechProvidersByIdImportModelsData['body'], ctx) =>
    (await postSpeechProvidersByIdImportModels({ path: { id }, body, ...ctx, throwOnError: true })).data,
  testModel: async (id, body: PostSpeechModelsByIdTestData['body'], ctx): Promise<Blob> => {
    const { data } = await postSpeechModelsByIdTest({
      path: { id },
      body,
      parseAs: 'blob',
      ...ctx,
      throwOnError: true,
    })
    return data as unknown as Blob
  },
})

export const transcriptionCapabilityQueries = createCapabilityProviderQueries('transcription', {
  listHead: QUERY_KEY_HEADS.transcriptionProviders,
  metaHead: QUERY_KEY_HEADS.transcriptionProvidersMeta,
  getMeta: async (ctx) => (await getTranscriptionProvidersMeta({ ...ctx, throwOnError: true })).data,
  list: async (ctx) => (await getTranscriptionProviders({ ...ctx, throwOnError: true })).data,
  getById: async (id, ctx) =>
    (await getTranscriptionProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  create: async (body: PostProvidersFromTemplateData['body'], ctx) =>
    (await postProvidersFromTemplate({ body, ...ctx, throwOnError: true })).data,
  update: async (id, body: PutProvidersByIdData['body'], ctx) =>
    (await putProvidersById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  remove: async (id, ctx) =>
    (await deleteProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  listModels: async (ctx) => (await getTranscriptionModels({ ...ctx, throwOnError: true })).data,
  listProviderModels: async (id, ctx) =>
    (await getTranscriptionProvidersByIdModels({ path: { id }, ...ctx, throwOnError: true })).data,
  getModelById: async (id, ctx) =>
    (await getTranscriptionModelsById({ path: { id }, ...ctx, throwOnError: true })).data,
  updateModel: async (id, body: PutTranscriptionModelsByIdData['body'], ctx) =>
    (await putTranscriptionModelsById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  getModelCapabilities: async (id, ctx) =>
    (await getTranscriptionModelsByIdCapabilities({ path: { id }, ...ctx, throwOnError: true })).data,
  importModels: async (id, body: PostTranscriptionProvidersByIdImportModelsData['body'], ctx) =>
    (await postTranscriptionProvidersByIdImportModels({ path: { id }, body, ...ctx, throwOnError: true })).data,
  testModel: async (id, body: PostTranscriptionModelsByIdTestData['body'], ctx) =>
    (await postTranscriptionModelsByIdTest({ path: { id }, body, ...ctx, throwOnError: true })).data,
})

export interface TranscribeAudioInput {
  readonly modelId: string
  readonly file: File
  readonly teamId?: string
  readonly signal?: AbortSignal
}

export async function transcribeAudio({
  modelId,
  file,
  teamId,
  signal,
}: TranscribeAudioInput): Promise<string> {
  const { data } = await postTranscriptionModelsByIdTest({
    path: { id: modelId },
    body: { file },
    signal,
    headers: dataPlaneTeamHeaders(teamId),
    throwOnError: true,
  })
  return data?.text?.trim() ?? ''
}

export const videoCapabilityQueries = createCapabilityProviderQueries('video', {
  listHead: QUERY_KEY_HEADS.videoProviders,
  metaHead: QUERY_KEY_HEADS.videoProvidersMeta,
  getMeta: async (ctx) => (await getVideoProvidersMeta({ ...ctx, throwOnError: true })).data,
  list: async (ctx) => (await getVideoProviders({ ...ctx, throwOnError: true })).data,
  getById: async (id, ctx) =>
    (await getVideoProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  create: async (body: PostProvidersFromTemplateData['body'], ctx) =>
    (await postProvidersFromTemplate({ body, ...ctx, throwOnError: true })).data,
  update: async (id, body: PutProvidersByIdData['body'], ctx) =>
    (await putProvidersById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  remove: async (id, ctx) =>
    (await deleteProvidersById({ path: { id }, ...ctx, throwOnError: true })).data,
  listModels: async (ctx) => (await getVideoModels({ ...ctx, throwOnError: true })).data,
  listProviderModels: async (id, ctx) =>
    (await getVideoProvidersByIdModels({ path: { id }, ...ctx, throwOnError: true })).data,
  getModelById: async (id, ctx) =>
    (await getVideoModelsById({ path: { id }, ...ctx, throwOnError: true })).data,
  updateModel: async (id, body: PutVideoModelsByIdData['body'], ctx) =>
    (await putVideoModelsById({ path: { id }, body, ...ctx, throwOnError: true })).data,
  importModels: async (id, body: PostVideoProvidersByIdImportModelsData['body'], ctx) =>
    (await postVideoProvidersByIdImportModels({ path: { id }, body, ...ctx, throwOnError: true })).data,
})
