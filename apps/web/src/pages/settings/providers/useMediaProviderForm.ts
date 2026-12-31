import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import {
  normalizeProviderConfigFields,
  type ProviderConfigField,
  useCreateProviderFromTemplateMutation,
  useDeleteProviderMutation,
  useUpdateProviderMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useCapabilityEditor, type CapabilitySource } from './CapabilityProvider'
import { bindProviderFields, useProviderDraft, type ProviderDraft } from './useProviderDraft'
import { cloneConfigRecord, sanitizeConfigRecord, type ProviderRecord } from './gallery-sections'
import { useProviderViewActive } from './useProviderViewActive'

interface MediaProvider {
  id?: string
  provider_template_id?: string
  client_type?: string
  name?: string
  enable?: boolean
  config?: unknown
}

interface MediaForm {
  domain: 'speech' | 'transcription' | 'video'
  provider: MediaProvider
  serverDetail?: MediaProvider
  onProviderChange: (provider: ProviderRecord) => void
  onMaterialized: (provider: ProviderRecord) => void
  onDirtyChange?: (dirty: boolean) => void
  onDeleted: () => void
  schema: unknown
  queries: CapabilitySource['queries']
  importModels: (id: string) => Promise<unknown>
  invalidate: (id: string) => Promise<void>
}

// Saved media credentials come back masked. Keep those placeholders out of
// editable values, including when a response masks a newly submitted key.
function mediaConfig(fields: readonly ProviderConfigField[], config: unknown) {
  const values = cloneConfigRecord(config as Record<string, unknown> | undefined)
  const savedSecrets = new Set<string>()
  for (const { key, secret } of fields) {
    if (secret && values[key]) {
      savedSecrets.add(key)
      delete values[key]
    }
  }
  return { values, savedSecrets }
}

function mediaChanges(fields: readonly ProviderConfigField[], draft: ProviderDraft) {
  const patch: Record<string, unknown> = {}
  for (const { key, secret, readonly } of fields) {
    if (readonly) continue
    const value = draft.config[key]
    const saved = draft.baseline.config[key]
    if (secret) {
      if (typeof value === 'string' && value.trim()) patch[key] = value.trim()
    } else if (JSON.stringify(value) !== JSON.stringify(saved)) {
      // PUT merges individual keys. Omitting an overridden URL would leave it set.
      if (value === '' && saved == null) continue
      patch[key] = value ?? null
    }
  }
  return patch
}

export function useMediaProviderForm({
  domain, provider, serverDetail, schema, queries, onProviderChange, onMaterialized,
  onDeleted, onDirtyChange, importModels, invalidate,
}: MediaForm) {
  const m = useMessages()
  const isActive = useProviderViewActive()
  const create = useCreateProviderFromTemplateMutation()
  const update = useUpdateProviderMutation()
  const remove = useDeleteProviderMutation()
  const fields = normalizeProviderConfigFields(schema)
  const id = serverDetail?.id ?? provider.id
  const activeId = id ? `id:${id}` : `template:${provider.provider_template_id ?? provider.client_type}`
  const server = mediaConfig(fields, serverDetail?.config ?? provider.config)
  const draft = useProviderDraft(activeId, {
    name: serverDetail?.name ?? provider.name ?? '', config: server.values,
  })
  const [unfinishedId, setUnfinishedId] = useState<string>()
  const patch = mediaChanges(fields, draft)
  const fieldsChanged = draft.name !== draft.baseline.name || Object.keys(patch).length > 0

  const pendingDisable = Boolean(unfinishedId && unfinishedId === provider.id)
  const isDirty = pendingDisable || fieldsChanged
  useEffect(() => {
    onDirtyChange?.(isDirty)
  }, [isDirty, onDirtyChange])

  // The template API always creates an enabled provider. The second write
  // and catalog import must be resumable without posting the template again.
  async function save(toggle?: boolean) {
    const name = draft.name.trim() || provider.name || ''
    const config = sanitizeConfigRecord({ ...draft.baseline.config, ...patch })
    const enable = toggle ?? (provider.id ? provider.enable : false)
    let target = provider.id
    const initialize = !target || pendingDisable
    let disabling = false
    try {
      if (!target) {
        const template = provider.provider_template_id
        if (!template) throw new Error(`Missing ${domain} provider template`)
        const created = await create.mutateAsync({ body: { template_id: template, domain, name, config } })
        target = created.id
        if (!target) throw new Error(`Missing ${domain} provider ID`)
        if (isActive()) {
          draft.accept({ name, config: mediaConfig(fields, created.config ?? config).values }, `id:${target}`)
          onMaterialized(created)
        }
      }

      if (provider.id || !enable) {
        // The switch on a saved provider must not publish an unfinished draft.
        // A new template already sent its configuration on creation.
        const saveFields = provider.id && toggle === undefined
        const body = saveFields ? { name, config: patch, client_type: provider.client_type, enable } : { enable }
        disabling = initialize && !enable
        const saved = await update.mutateAsync({ id: target, body })
        disabling = false
        if (isActive()) {
          if (saveFields) draft.accept({ name, config: mediaConfig(fields, saved.config ?? config).values })
          onProviderChange(saved)
        }
      }

      setUnfinishedId(undefined)
      if (initialize) {
        try {
          await importModels(target)
        } catch (error) {
          const fallback = domain === 'video' ? m.video_importFailed()
            : domain === 'speech' ? m.speech_importFailed() : m.transcription_importFailed()
          toastApiError(error, fallback)
        }
      }
      if (toggle === undefined && isActive()) {
        toast.success(domain === 'video' ? m.video_saveSuccess()
          : domain === 'speech' ? m.speech_saveSuccess() : m.transcription_saveSuccess())
      }
      await invalidate(target)
    } catch (error) {
      if (disabling && target) {
        setUnfinishedId(target)
        toast.error(m.provider_disableIncomplete())
      } else {
        toastApiError(error, m.common_saveFailed())
      }
    }
  }

  async function handleDelete() {
    if (!provider.id) return
    try {
      await remove.mutateAsync({ id: provider.id })
      if (!isActive()) return
      onDirtyChange?.(false)
      toast.success(m.common_deleteSuccess())
      await invalidate(provider.id)
      if (isActive()) onDeleted()
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  return useCapabilityEditor({
    domain, name: provider.name ?? '', enabled: Boolean(provider.enable), queries,
    onToggle: save, onDelete: provider.id ? handleDelete : undefined,
    configuration: {
      draft, inputs: bindProviderFields(fields, draft, server.savedSecrets), onSave: () => save(),
      toggleSavesConfig: !provider.id,
      retryDisable: pendingDisable ? () => save(false) : undefined,
    },
  })
}
