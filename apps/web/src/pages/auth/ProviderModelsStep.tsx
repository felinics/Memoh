import { useState } from 'react'
import { Button, Select, SettingsRow } from '@memohai/ui'
import { useProviderModelsQuery, useUpdateModelMutation, withoutLegacyKeys } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { CreateModelDialog } from '../settings/providers/CreateModelDialog'
import { useProviderModelCatalog } from '../settings/providers/useProviderModelCatalog'

export function ProviderModelsStep({ providerId, clientType, onContinue }: {
  providerId: string
  clientType: string
  onContinue: (id?: string) => void
}) {
  const m = useMessages()
  const [creating, setCreating] = useState(false)
  const [selection, setSelection] = useState('')
  const catalog = useProviderModelCatalog()
  const query = useProviderModelsQuery(providerId)
  const update = useUpdateModelMutation()
  const models = (query.data ?? []).filter(model => model.type === 'chat' && model.id && model.model_id)
  const selected = models.find(model => model.model_id === selection) ?? models[0]
  const busy = update.isPending || catalog.isPending || query.isFetching

  async function importModels() {
    try {
      await catalog.importProviderModels({ id: providerId, client_type: clientType }, { fromEndpoint: true })
    } catch (error) {
      toastApiError(error, m.models_importFailed())
    }
  }

  async function proceed() {
    if (!selected?.id) return
    try {
      if (!selected.enable) {
        await update.mutateAsync({
          id: selected.id, providerId,
          body: {
            model_id: selected.model_id, name: selected.name, provider_id: providerId, type: selected.type,
            config: withoutLegacyKeys(selected.config), enable: true,
          },
        })
      }
      onContinue(selected.id)
    } catch (error) {
      toastApiError(error, m.models_toggleFailed())
    }
  }

  return (
    <div className="grid gap-4">
      <div className="flex flex-wrap gap-2">
        <Button variant="secondary" loading={catalog.isPending} disabled={busy} onClick={() => void importModels()}>{m.models_importModels()}</Button>
        <Button variant="secondary" disabled={busy} onClick={() => setCreating(true)}>{m.models_addModel()}</Button>
      </div>
      {query.isError ? <Button variant="ghost" onClick={() => void query.refetch()}>{m.common_retry()}</Button>
        : selected ? (
          <SettingsRow first label={m.bots_agent_defaultModel()}>
            <Select label={m.bots_agent_defaultModel()} value={selected.model_id ?? ''} onValueChange={setSelection} disabled={busy}
              options={models.map(model => ({ value: model.model_id ?? '', label: model.name || model.model_id || '' }))} />
          </SettingsRow>
        ) : <p className="text-sm text-ink-2">{busy ? m.common_loading() : m.models_emptyDescription()}</p>}
      <div className="flex items-center justify-between">
        <Button variant="ghost" disabled={busy} onClick={() => onContinue()}>{m.onboarding_skip()}</Button>
        <Button disabled={busy || !selected} loading={update.isPending} onClick={() => void proceed()}>{m.onboarding_next()}</Button>
      </div>
      <CreateModelDialog open={creating} onOpenChange={setCreating} providerId={providerId} clientType={clientType}
        defaultType="chat" hideType onCreated={setSelection} />
    </div>
  )
}
