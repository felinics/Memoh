import { useQueryClient } from '@tanstack/react-query'
import { useEffect } from 'react'
import { toast } from 'sonner'
import {
  fetchCapabilityQueries,
  normalizeProviderConfigFields,
  providerConfigDefaults,
  searchCapabilityQueries,
  useCurrentTeamId,
} from '@/data'
import { getMessages, useMessages, type Messages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { SearchProviderLogo } from '@/shared/icons'
import { CapabilityProvider, useCapabilityEditor } from './CapabilityProvider'
import {
  cloneConfigRecord,
  type FetchProviderMetaRecord,
  type FetchProviderRecord,
  type SearchProviderMetaRecord,
  type SearchProviderRecord,
} from './gallery-sections'
import { bindProviderFields, useProviderDraft } from './useProviderDraft'
import { useProviderViewActive } from './useProviderViewActive'

export type WebProviderKind = 'search' | 'fetch'
export type WebProviderRecord = SearchProviderRecord | FetchProviderRecord

export function getSearchProviderDisplayName(
  providerKey: string,
  m: Messages = getMessages(),
): string {
  switch (providerKey) {
    case 'native':
      return m.webSearch_providerNames_native()
    case 'memoh':
      return m.webSearch_providerNames_memoh()
    case 'cloudflare_markdown':
      return m.webSearch_providerNames_cloudflare_markdown()
    case 'brave':
      return m.webSearch_providerNames_brave()
    case 'bing':
      return m.webSearch_providerNames_bing()
    case 'google':
      return m.webSearch_providerNames_google()
    case 'tavily':
      return m.webSearch_providerNames_tavily()
    case 'sogou':
      return m.webSearch_providerNames_sogou()
    case 'serper':
      return m.webSearch_providerNames_serper()
    case 'searxng':
      return m.webSearch_providerNames_searxng()
    case 'jina':
      return m.webSearch_providerNames_jina()
    case 'exa':
      return m.webSearch_providerNames_exa()
    case 'bocha':
      return m.webSearch_providerNames_bocha()
    case 'duckduckgo':
      return m.webSearch_providerNames_duckduckgo()
    case 'yandex':
      return m.webSearch_providerNames_yandex()
    case 'deepseek':
      return m.webSearch_providerNames_deepseek()
    default:
      return providerKey
  }
}

export function getFetchProviderDisplayName(
  providerKey: string,
  m: Messages = getMessages(),
): string {
  switch (providerKey) {
    case 'native':
      return m.webSearch_fetchProviderNames_native()
    case 'memoh':
      return m.webSearch_fetchProviderNames_memoh()
    case 'jina':
      return m.webSearch_fetchProviderNames_jina()
    case 'cloudflare_markdown':
      return m.webSearch_fetchProviderNames_cloudflare_markdown()
    default:
      return providerKey
  }
}

function webProviderIdentity(kind: WebProviderKind, provider: WebProviderRecord): string {
  return provider.id ? `${kind}:id:${provider.id}` : `${kind}:draft:${provider.provider ?? ''}`
}

export interface WebSearchDetailViewProps {
  readonly kind: WebProviderKind
  readonly provider: WebProviderRecord
  readonly onProviderChange: (provider: WebProviderRecord) => void
  readonly onMaterialized: (provider: WebProviderRecord) => void
  readonly onDirtyChange?: (dirty: boolean) => void
}

export function WebSearchDetailView({
  kind,
  provider,
  onProviderChange,
  onMaterialized,
  onDirtyChange,
}: WebSearchDetailViewProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const isActive = useProviderViewActive()

  const isFetch = kind === 'fetch'
  const searchMetaQuery = searchCapabilityQueries.useMetaQuery({ enabled: !isFetch })
  const fetchMetaQuery = fetchCapabilityQueries.useMetaQuery({ enabled: isFetch })

  const createSearchMutation = searchCapabilityQueries.useCreateMutation()
  const updateSearchMutation = searchCapabilityQueries.useUpdateMutation()
  const deleteSearchMutation = searchCapabilityQueries.useDeleteMutation()
  const createFetchMutation = fetchCapabilityQueries.useCreateMutation()
  const updateFetchMutation = fetchCapabilityQueries.useUpdateMutation()
  const deleteFetchMutation = fetchCapabilityQueries.useDeleteMutation()

  const metaList = (isFetch ? fetchMetaQuery.data : searchMetaQuery.data) as
    | readonly (SearchProviderMetaRecord | FetchProviderMetaRecord)[]
    | undefined

  const providerKey = provider.provider ?? ''
  const isMemoh = providerKey === 'memoh'
  const isNative = isFetch && providerKey === 'native'
  const isManaged = isMemoh || isNative

  const currentMeta = metaList?.find((item) => item.provider === providerKey) ?? null
  const configFields = normalizeProviderConfigFields(currentMeta?.config_schema)

  const defaults = providerConfigDefaults(currentMeta?.config_schema)
  const draft = useProviderDraft(webProviderIdentity(kind, provider), {
    name: provider.name ?? '',
    config: { ...defaults, ...provider.config },
  })
  const { name, config: configData, baseline } = draft
  const isDirty = !isManaged
    && (name !== baseline.name || JSON.stringify(configData) !== JSON.stringify(baseline.config))

  useEffect(() => {
    onDirtyChange?.(isDirty)
  }, [isDirty, onDirtyChange])

  async function createWebProvider(payload: {
    name: string
    provider: string
    config: Record<string, unknown>
  }): Promise<WebProviderRecord> {
    const raw = isFetch
      ? await createFetchMutation.mutateAsync({
          body: {
            name: payload.name,
            provider: payload.provider as never,
            config: payload.config,
          },
        })
      : await createSearchMutation.mutateAsync({
          body: {
            name: payload.name,
            provider: payload.provider as never,
            config: payload.config,
          },
        })
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
      throw new Error('provider creation returned no data')
    }
    return raw as WebProviderRecord
  }

  async function updateWebProvider(
    id: string,
    body: {
      name?: string
      provider?: string
      config?: Record<string, unknown>
      enable?: boolean
    },
  ): Promise<WebProviderRecord | undefined> {
    const raw = isFetch
      ? await updateFetchMutation.mutateAsync({
          id,
          body: body as never,
        })
      : await updateSearchMutation.mutateAsync({
          id,
          body: body as never,
        })
    return raw && typeof raw === 'object' && !Array.isArray(raw)
      ? (raw as WebProviderRecord)
      : undefined
  }

  // Search and fetch replace the config as a whole, including any saved
  // credentials and keys not represented by the current schema.
  async function materializeProvider(submittedName: string) {
    const created = await createWebProvider({
      name: submittedName, provider: providerKey, config: cloneConfigRecord(configData),
    })
    if (!created.id) throw new Error('provider creation returned no id')
    if (isActive()) {
      draft.accept({ name: submittedName, config: { ...defaults, ...configData } }, webProviderIdentity(kind, created))
      onMaterialized(created)
    }
    return created
  }

  async function handleToggleEnable(nextEnable: boolean) {
    if (isNative) return
    let prev = provider.id ? provider.enable !== false : Boolean(provider.enable)
    let materialized: WebProviderRecord | undefined
    onProviderChange({ ...provider, enable: nextEnable })

    try {
      if (!provider.id) {
        const created = await materializeProvider(name.trim() || provider.name || providerKey)
        materialized = created
        prev = Boolean(created.enable)
        if (prev !== nextEnable && created.id) {
          const updated =
            (await updateWebProvider(created.id, { enable: nextEnable }))
            ?? { ...created, enable: nextEnable }
          if (!isActive()) return
          onMaterialized(updated)
        }
        toast.success(isFetch ? m.webSearch_saveFetchSuccess() : m.webSearch_saveSuccess())
        return
      }

      const updated =
        (await updateWebProvider(provider.id, { enable: nextEnable }))
        ?? { ...provider, enable: nextEnable }
      if (!isActive()) return
      onMaterialized(updated)
    } catch (error) {
      if (!isActive()) return
      if (materialized?.id) {
        const restored = { ...materialized, enable: prev }
        onMaterialized(restored)
      } else {
        onProviderChange({ ...provider, enable: prev })
      }
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleSave() {
    if (isManaged) return
    const trimmedName = name.trim()
    try {
      if (!provider.id) {
        await materializeProvider(trimmedName)
        if (isActive()) toast.success(isFetch ? m.webSearch_saveFetchSuccess() : m.webSearch_saveSuccess())
        return
      }

      const updated =
        (await updateWebProvider(provider.id, {
          name: trimmedName,
          provider: providerKey,
          config: cloneConfigRecord(configData),
        })) ?? { ...provider, name: trimmedName, config: cloneConfigRecord(configData) }

      if (!isActive()) return
      draft.accept({ name: trimmedName, config: { ...defaults, ...configData } })
      onMaterialized(updated)
      toast.success(isFetch ? m.webSearch_saveFetchSuccess() : m.webSearch_saveSuccess())
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleDelete() {
    if (!provider.id || isManaged) return
    const targetId = provider.id
    try {
      if (isFetch) {
        await deleteFetchMutation.mutateAsync({ id: targetId })
      } else {
        await deleteSearchMutation.mutateAsync({ id: targetId })
      }

      if (!isActive()) return
      const listKey = isFetch
        ? fetchCapabilityQueries.keys.list(teamId)
        : searchCapabilityQueries.keys.list(teamId)
      queryClient.setQueryData<WebProviderRecord[] | undefined>(listKey, (current) =>
        Array.isArray(current) ? current.filter((item) => item.id !== targetId) : current,
      )

      const currentMessages = getMessages()
      const resetEntry: WebProviderRecord = {
        name:
          currentMeta?.display_name
          ?? (isFetch
            ? getFetchProviderDisplayName(providerKey, currentMessages)
            : getSearchProviderDisplayName(providerKey, currentMessages)),
        provider: providerKey as never,
        enable: false,
        config: providerConfigDefaults(currentMeta?.config_schema),
      }
      onMaterialized(resetEntry)
      toast.success(
        isFetch
          ? currentMessages.webSearch_deleteFetchSuccess()
          : currentMessages.webSearch_deleteSuccess(),
      )
    } catch (error) {
      const currentMessages = getMessages()
      toastApiError(
        error,
        isFetch
          ? currentMessages.webSearch_deleteFetchFailed()
          : currentMessages.webSearch_deleteFailed(),
      )
    }
  }

  const editor = useCapabilityEditor({
    domain: kind,
    name: provider.name ?? '',
    enabled: provider.id ? provider.enable !== false : Boolean(provider.enable),
    onToggle: handleToggleEnable,
    onDelete: provider.id && !isManaged ? handleDelete : undefined,
    deleteTitle: isFetch ? m.webSearch_deleteFetchConfirm() : m.webSearch_deleteConfirm(),
    queries: [isFetch ? fetchMetaQuery : searchMetaQuery],
    fixed: isNative,
    configuration: isManaged ? undefined : {
      draft, inputs: bindProviderFields(configFields, draft), onSave: handleSave,
      toggleSavesConfig: !provider.id,
      unsupported: Boolean(metaList && !currentMeta && providerKey),
    },
  })

  return (
    <CapabilityProvider
      key={webProviderIdentity(kind, provider)}
      editor={editor}
      leading={<SearchProviderLogo provider={providerKey} size="md" />}
    />
  )
}
