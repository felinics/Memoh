import { useState } from 'react'
import { Button, Input, Select, SettingsRow, SettingsSection, Switch, Textarea } from '@memohai/ui'
import { toast } from 'sonner'
import { useBotNetwork, useBotSettingsQuery, useUpsertBotSettingsMutation, type NetworkField, type NetworkState } from '@/data'
import { useMessages, type Messages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

type NetworkDraft = { overlay_enabled: boolean; overlay_provider: string; overlay_config: Record<string, unknown> }

function statusLabel(state: NetworkState, m: Messages) {
  const labels: Record<NetworkState, string> = {
    ready: m.oss_networkState_connected(), starting: m.oss_networkState_connecting(),
    degraded: m.oss_networkState_degraded(), needs_login: m.oss_networkState_needsLogin(),
    missing: m.oss_networkState_notAttached(), workspace_missing: m.oss_networkState_workspaceMissing(),
    stopped: m.oss_networkState_stopped(), unsupported: m.oss_networkState_unsupported(),
    disabled: m.oss_networkState_disabled(), unknown: m.oss_networkState_unknown(),
    unauthorized: m.oss_networkState_unauthorized(), needs_config: m.oss_networkState_needsConfig(),
  }
  return labels[state] ?? labels.unknown
}

function ConfigField({ field, value, update }: { field: NetworkField; value: unknown; update: (value: unknown) => void }) {
  const label = field.title || field.key
  const input = { 'aria-label': label, disabled: field.readonly, required: field.required, placeholder: field.placeholder, value: String(value ?? '') }
  if (field.type === 'bool') return <Switch aria-label={label} disabled={field.readonly} checked={value === true} onCheckedChange={update} />
  if (field.type === 'enum') return <Select label={label} disabled={field.readonly} value={input.value} options={(field.enum ?? []).map(item => ({ value: item, label: item }))} onValueChange={update} />
  if (field.type === 'number') return <Input {...input} type="number" {...field.constraint} onChange={e => update(e.target.value ? e.target.valueAsNumber : undefined)} />
  if (field.secret || field.type === 'secret') return <Input {...input} type="password" autoComplete="new-password" onChange={e => update(e.target.value)} />
  if (field.multiline || field.type === 'textarea') return <Textarea {...input} onChange={e => update(e.target.value)} />
  return <Input {...input} onChange={e => update(e.target.value)} />
}

export function NetworkSection({ botId, target }: { botId: string; target: string }) {
  const m = useMessages()
  const { data } = useBotSettingsQuery(botId)
  const save = useUpsertBotSettingsMutation()
  const [draft, setDraft] = useState<NetworkDraft | null>(null)
  const [confirmLogout, setConfirmLogout] = useState(false)
  const current = draft ?? {
    overlay_enabled: data?.overlay_enabled ?? false,
    overlay_provider: data?.overlay_provider ?? '',
    overlay_config: data?.overlay_config ?? {},
  }
  const { overlay_enabled: enabled, overlay_provider: provider, overlay_config: config } = current
  const network = useBotNetwork(botId, enabled, data?.overlay_enabled ? data.overlay_provider ?? '' : '')
  const descriptor = network.meta.data?.find(row => row.kind === provider)
  const status = network.status.data
  const authUrl = status?.details?.auth_url
  const fields = (descriptor?.config_schema.fields ?? []).filter(field => field.key !== 'exit_node').sort((a, b) => (a.order ?? 0) - (b.order ?? 0))
  const busy = save.isPending || network.logout.isPending
  const update = (key: string, value: unknown) => setDraft({ ...current, overlay_config: { ...config, [key]: value } })
  function renderField(field: NetworkField) {
    return (
      <SettingsRow key={field.key} label={field.title || field.key} description={field.description}>
        <ConfigField field={field} value={config[field.key] ?? field.default} update={value => update(field.key, value)} />
      </SettingsRow>
    )
  }
  async function apply() {
    if (!draft || busy) return
    if (enabled && !descriptor) return toast.error(m.bots_settings_overlayProviderRequired())
    try {
      await save.mutateAsync({ botId, body: draft })
      setDraft(null)
      setConfirmLogout(false)
      await network.refresh()
      toast.success(m.bots_settings_saveSuccess())
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }
  async function logout() {
    try {
      await network.logout.mutateAsync()
      setConfirmLogout(false)
      toast.success(m.oss_networkLogoutSuccess())
    } catch (error) {
      toastApiError(error, m.oss_networkLogoutFailed())
    }
  }
  if (!data) return null
  return (
    <form onSubmit={event => { event.preventDefault(); void apply() }}>
      <fieldset disabled={busy} className="min-w-0">
        <SettingsSection target={target} title={m.oss_networkPageTitle()}>
          <SettingsRow first label={m.oss_networkSDWANSectionTitle()} description={m.oss_networkSDWANSectionHint()}>
            <Switch aria-label={m.oss_networkSDWANSectionTitle()} checked={enabled} onCheckedChange={value => setDraft({ ...current, overlay_enabled: value })} />
          </SettingsRow>
          {enabled && <>
            <SettingsRow label={m.bots_settings_overlayProviderFieldLabel()}>
              {network.meta.isError ? <Button type="button" onClick={() => void network.meta.refetch()}>{m.common_retry()}</Button> : (
                <Select label={m.bots_settings_overlayProviderFieldLabel()} placeholder={m.bots_settings_overlayProviderPlaceholder()} value={provider}
                  options={(network.meta.data ?? []).map(item => ({ value: item.kind, label: item.display_name }))}
                  onValueChange={value => { if (value !== provider) setDraft({ ...current, overlay_provider: value, overlay_config: {} }) }} />
              )}
            </SettingsRow>
            {fields.filter(field => !field.collapsed).map(renderField)}
            {fields.some(field => field.collapsed) && <details className="p-3"><summary>{m.common_advanced()}</summary>{fields.filter(field => field.collapsed).map(renderField)}</details>}
            {descriptor?.capabilities.exit_node && <SettingsRow label={m.oss_networkExitNode()} description={m.oss_networkExitNodeDescription()}>
              {provider !== data.overlay_provider || !data.overlay_enabled ? m.oss_networkNodesPendingSave() : (
                <Select label={m.oss_networkExitNode()} value={String(config.exit_node || '')}
                  options={[{ value: '', label: m.common_none() }, ...(network.nodes.data?.items ?? []).filter(node => node.can_exit_node).map(node => ({ value: node.value, label: node.display_name }))]}
                  onValueChange={value => update('exit_node', value || undefined)} />
              )}
            </SettingsRow>}
            {!draft && <>
              <SettingsRow label={m.common_status()} description={status?.message || status?.description}>
                {status ? statusLabel(status.state, m) : network.status.isError ? m.oss_networkActionFailed() : m.common_loading()}
                <Button type="button" variant="ghost" onClick={() => void network.refresh()}>{m.common_refresh()}</Button>
              </SettingsRow>
              {status?.network_ip && <SettingsRow label={m.oss_networkStatusIP()}>{status.network_ip}</SettingsRow>}
              {status?.state === 'needs_login' && typeof authUrl === 'string' && /^https?:\/\//i.test(authUrl) && (
                <SettingsRow><a target="_blank" rel="noopener noreferrer" href={authUrl}>{m.oss_networkOpenLoginPage()}</a></SettingsRow>
              )}
              {status?.attached && <SettingsRow label={confirmLogout ? m.oss_networkLogoutConfirm() : undefined}>
                {confirmLogout && <Button type="button" variant="ghost" onClick={() => setConfirmLogout(false)}>{m.common_cancel()}</Button>}
                <Button type="button" variant="secondary" onClick={() => confirmLogout ? void logout() : setConfirmLogout(true)}>{m.oss_networkLogout()}</Button>
              </SettingsRow>}
            </>}
          </>}
          {draft && <SettingsRow>
            <Button type="button" variant="secondary" onClick={() => setDraft(null)}>{m.common_cancel()}</Button>
            <Button type="submit" disabled={busy}>{m.common_save()}</Button>
          </SettingsRow>}
        </SettingsSection>
      </fieldset>
    </form>
  )
}
