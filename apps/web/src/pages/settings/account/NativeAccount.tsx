import { useState } from 'react'
import { useModelsQuery, useProvidersQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { AvatarEditDialog, useAvatarPreview } from '@/shared/avatar-editor'
import { modelOptionEntries } from '@/shared/model-select'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { getTimezoneOptions } from '@/shared/timezone-select'
import { ConnectedAccountsSection } from './ConnectedAccountsSection'
import { PasswordDialog } from './PasswordDialog'
import { activeEdition } from '@/editions'
import { useAccountLogout } from './SessionSection'

interface AccountProps {
  userId: string
  username: string
  email: string
  displayName: string
  avatarUrl: string
  fallback: string
  timezone: string
  timezoneBusy: boolean
  retryTimezone?: () => void
  supportsPlatformAccount: boolean
  saveProfile: (patch: { displayName?: string; avatarUrl?: string; timezone?: string }) => Promise<boolean>
  titleModel?: {
    id: string
    loading: boolean
    busy: boolean
    error?: string
    retry: () => void
    select: (id: string) => void
  }
  onboarding?: { label: string; description: string; busy: boolean; restart: () => void }
}

export function NativeAccount({
  userId, username, email, displayName, avatarUrl, fallback, timezone, timezoneBusy,
  supportsPlatformAccount, saveProfile, retryTimezone, titleModel, onboarding,
}: AccountProps) {
  const m = useMessages()
  const [detail, setDetail] = useState<'avatar' | 'password' | 'connections' | null>(null)
  const [draft, setDraft] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  const avatar = useAvatarPreview(avatarUrl)
  const password = activeEdition.usePasswordEnabled()
  const logout = useAccountLogout()
  const loadModels = Boolean(titleModel && !titleModel.error && !titleModel.loading)
  const models = useModelsQuery({ enabled: loadModels })
  const providers = useProvidersQuery({ enabled: loadModels })
  const back = () => setDetail(null)

  if (detail === 'connections') return <ConnectedAccountsSection onBack={back} />
  if (detail === 'password') {
    return <PasswordDialog open onOpenChange={back} supportsPlatformAccount={supportsPlatformAccount} />
  }
  if (detail === 'avatar') {
    return (
      <AvatarEditDialog
        open onOpenChange={back} value={avatarUrl} fallback={fallback}
        title={m.settings_avatarUrl()}
        onConfirm={next => saveProfile({ avatarUrl: next })}
      />
    )
  }
  if (draft !== null) {
    const save = async () => {
      if (saving) return
      setSaving(true)
      if (await saveProfile({ displayName: draft })) setDraft(null)
      setSaving(false)
    }
    return (
      <NativePanel
        name="account/name"
        title={m.settings_displayName()}
        onBack={() => { if (!saving) setDraft(null) }}
        action={settings.action('save', m.common_save(), save, { disabled: saving })}
        groups={[settings.group(undefined,
          settings.field('name', m.settings_displayName(), draft, setDraft, { hint: username, disabled: saving }),
        )]}
      />
    )
  }

  const identity = [username, email].filter((v, i, values) => v && values.indexOf(v) === i).join(', ')
  const modelOptions = modelOptionEntries(
    (models.data ?? []).filter(model => model.enable !== false), providers.data ?? [], 'chat',
  )
  const preferences = settings.group(m.settings_preferencesSection(),
    settings.choice('timezone', m.settings_timezone(), timezone,
      getTimezoneOptions().map(option => ({ value: option.value, label: option.label, description: option.offset })),
      next => saveProfile({ timezone: next }),
      { disabled: timezoneBusy, target: 'settings.account.timezone' },
    ),
    retryTimezone && settings.action('retry-zone', m.common_retry(), retryTimezone, {
      description: m.settings_timezoneWorkspaceSyncFailed(),
    }),
    titleModel && (titleModel.error
      ? settings.action('retry-model', m.common_retry(), titleModel.retry, {
          description: titleModel.error, target: 'settings.account.title-model',
        })
      : settings.choice('model', m.settings_titleModel(), titleModel.id, [
          { label: m.settings_titleModelPlaceholder(), value: '' },
          ...modelOptions.map(item => ({ label: item.label, value: item.value, description: item.groupLabel })),
        ], titleModel.select, {
          description: m.settings_titleModelDescription(),
          disabled: titleModel.loading || titleModel.busy || models.isPending,
          target: 'settings.account.title-model',
        })),
  )

  return (
    <NativePanel
      name="account"
      groups={[
        settings.group(undefined,
          settings.image(fallback, avatar.image ?? '', 88),
          settings.action('name', displayName || fallback, () => setDraft(displayName), {
            value: m.common_edit(), description: identity, target: 'settings.account.profile-identity',
          }),
          settings.action('avatar', m.settings_avatarUrl(), () => setDetail('avatar'), { tone: 'link' }),
        ),
        { ...preferences, target: 'settings.account.profile' },
        settings.group(undefined,
          settings.action('connections', m.settings_connectedAccounts_title(), () => setDetail('connections'), {
            tone: 'link', target: 'settings.account.connected-accounts',
          }),
          (password || !supportsPlatformAccount) && settings.action('password', m.settings_changePassword(), () => setDetail('password'), {
            tone: 'link', target: 'settings.account.password',
          }),
        ),
        { ...settings.group(m.settings_sessionSection(),
          Boolean(userId) && settings.copy(m.settings_userID(), userId),
          settings.action('logout', m.auth_logout(), logout.handleLogout, {
            tone: 'danger', target: 'settings.account.logout', disabled: logout.isPending,
            confirm: { title: m.auth_logout(), description: logout.description },
          }),
        ), target: 'settings.account.session' },
        onboarding && settings.group(undefined,
          settings.action('onboarding', onboarding.label, onboarding.restart, {
            description: onboarding.description, disabled: onboarding.busy, target: 'settings.account.dev-onboarding',
          }),
        ),
      ]}
    />
  )
}
