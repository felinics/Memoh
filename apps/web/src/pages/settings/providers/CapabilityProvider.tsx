import { Button, CalloutBanner, SettingsSection } from '@memohai/ui'
import { useState, type ReactNode } from 'react'
import { toast } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { SchemaField, type SchemaBinding } from '@/shared/schema-field'
import { useNativeFields } from '@/shared/schema-field/native-schema'
import { form } from '@/shared/settings/form'
import { NativePanel, settings, type NativePanelProps } from '@/shared/settings/native-panel'
import { useFormAction } from '@/shared/settings/useFormAction'
import { MediaModelList, nativeMediaModels, type MediaModels } from './MediaModelList'
import { useNativeProvider } from './native-providers'
import { nativeProviderPage, providerDelete, ProviderConfiguration, ProviderField, ProviderHeading } from './ProviderEditor'
import type { ProviderDraft } from './useProviderDraft'

export interface CapabilitySource {
  domain: 'speech' | 'transcription' | 'video' | 'search' | 'fetch'
  name: string
  enabled: boolean
  onToggle: (enabled: boolean) => Promise<void>
  onDelete?: () => Promise<void>
  deleteTitle?: string
  queries: readonly { isLoading: boolean; isError: boolean; refetch: () => Promise<unknown> }[]
  fixed?: boolean
  configuration?: {
    draft: ProviderDraft
    inputs: readonly SchemaBinding[]
    toggleSavesConfig: boolean
    onSave: () => Promise<void>
    retryDisable?: () => Promise<void>
    unsupported?: boolean
  }
}

export function useCapabilityEditor(source: CapabilitySource) {
  const m = useMessages()
  const { pending, run } = useFormAction<'save' | 'enable' | 'delete'>()
  const { domain, configuration, name, onDelete, queries } = source
  const [submitted, setSubmitted] = useState(false)
  const loading = queries.some(query => query.isLoading)
  const failed = queries.filter(query => query.isError)
  const disabled = loading || failed.length > 0 || pending !== null
  const nameError = configuration && !configuration.draft.name.trim() ? m.provider_nameRequired() : undefined
  const missing = configuration?.inputs.find(({ field, value, secretSaved }) => {
    if (!field.required || secretSaved) return false
    if (value === undefined || value === null) return true
    if (typeof value === 'object') return !Object.keys(value).length
    return !String(value).trim()
  })
  const fieldError = missing && m.provider_requiredField({ field: missing.field.title || missing.fieldKey })

  function validate() {
    const message = nameError || fieldError
    setSubmitted(Boolean(message))
    if (message) toast.error(message)
    return !message
  }

  const header = {
    name,
    enable: form.toggle('enable', m.common_enable(), source.enabled,
      next => {
        if (next && configuration?.toggleSavesConfig && !validate()) return
        return run('enable', () => source.onToggle(next))
      }, { disabled: disabled || source.fixed }),
    remove: onDelete ? providerDelete(name, () => run('delete', onDelete), pending !== null, source.deleteTitle) : undefined,
  }
  const retry = failed.length ? form.action('retry', m.common_retry(), () => {
    failed.forEach(query => void query.refetch())
  }) : undefined

  function bindConfiguration(config: NonNullable<CapabilitySource['configuration']>) {
    const { draft, onSave, retryDisable, unsupported } = config
    const inputs = config.inputs.map(input => ({
      ...input, disabled, error: submitted && missing === input ? fieldError : undefined,
    }))
    return {
      name: form.field('name', m.common_name(), draft.name, draft.setName, {
        hint: m.common_namePlaceholder(), error: submitted ? nameError : undefined, disabled,
      }),
      inputs,
      notice: unsupported ? m.webSearch_unsupportedProvider() : undefined,
      save: retryDisable
        ? form.action('save', m.common_retry(), () => run('save', retryDisable), {
          tone: 'primary', disabled, description: m.provider_disableIncomplete(),
        })
        : form.action('save', m.provider_saveChanges(), () => {
          if (validate()) return run('save', onSave)
        }, { tone: 'primary', disabled }),
    }
  }

  return {
    header, domain, loading, pending, retry,
    title: m.provider_configurationTitle(),
    notice: source.fixed ? m.webSearch_nativeManaged() : undefined,
    config: configuration && bindConfiguration(configuration),
  }
}

type CapabilityEditor = ReturnType<typeof useCapabilityEditor>

function NativeCapability({ page, editor, models }: {
  page: NativePanelProps
  editor: CapabilityEditor
  models?: MediaModels
}) {
  const m = useMessages()
  const { header, config, notice, loading, pending, retry, title } = editor
  const controls = useNativeFields(config?.inputs ?? [])
  const panel = nativeProviderPage(page, header)
  return (
    <NativePanel
      {...panel}
      loading={loading || pending !== null}
      groups={[
        ...panel.groups,
        notice ? settings.group(title, settings.info(notice)) : undefined,
        retry && settings.group(undefined, settings.info(m.provider_loadFailed()), retry),
        config && settings.group(title, config.name, ...controls,
          config.notice ? settings.info(config.notice) : undefined, config.save),
        models && nativeMediaModels(models),
      ]}
    />
  )
}

export function CapabilityProvider({ editor, icon, leading, models, children }: {
  editor: CapabilityEditor
  icon?: string
  leading?: ReactNode
  models?: MediaModels
  children?: ReactNode
}) {
  const native = useNativeProvider()
  const m = useMessages()
  const { header, domain, config, title, retry, notice, pending } = editor
  if (native) return <NativeCapability page={native} editor={editor} models={models} />

  const prefix = `${domain}-provider`
  return (
    <div className="space-y-5">
      <ProviderHeading header={header} icon={icon} leading={leading} showEnableLabel={!leading} />
      {retry && (
        <CalloutBanner
          tone="danger"
          title={m.provider_loadFailed()}
          action={<Button variant="secondary" size="sm" onClick={retry.run}>{retry.label}</Button>}
        />
      )}
      {notice && (
        <SettingsSection title={title}>
          <p className="p-3.5 text-[12.5px] leading-relaxed text-ink-3">{notice}</p>
        </SettingsSection>
      )}
      {config && (
        <ProviderConfiguration id={`${prefix}-form`} title={title} save={config.save} saving={pending === 'save'}>
          <ProviderField item={config.name} prefix={prefix} />
          {config.inputs.map(input => <SchemaField key={input.fieldKey} idPrefix={prefix} {...input} />)}
          {config.notice && (
            <div className="p-3.5 text-[12.5px] text-ink-3">{config.notice}</div>
          )}
        </ProviderConfiguration>
      )}
      {models && <MediaModelList {...models} />}
      {children}
    </div>
  )
}
