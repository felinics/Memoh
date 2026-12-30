import { useRouter } from '@tanstack/react-router'
import {
  Button,
  SettingsRow,
  SettingsSection,
  Skeleton,
  TargetScope,
  useTargetAvailability,
} from '@memohai/ui'
import { useEffect, useRef, useState } from 'react'
import {
  currentWorkspaceSessionKey,
  getAuthSessionVersion,
  hasEstablishedBot,
  invalidateAccessSessionCache,
  readBotCreation,
  replayOnboardingSession,
  restartOnboardingSession,
  resolveApiErrorMessage,
  useBotsQuery,
  useCurrentTeamId,
  useCurrentUserQuery,
  useDataPlaneUserQuery,
  useServerCapabilitiesQuery,
  useSyncWorkspaceTimezoneMutation,
  useUpdateCurrentUserMutation,
  useUpdateDataPlaneUserMutation,
  useWorkspaceSessionKey,
  withAccountTimezoneLock,
} from '@/data'
import { activeEdition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ModelSelect } from '@/shared/model-select'
import { TimezoneSelect } from '@/shared/timezone-select'
import { ConnectedAccountsSection } from './ConnectedAccountsSection'
import { ProfileIdentityCard } from './ProfileIdentityCard'
import { SessionSection } from './SessionSection'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { NativeAccount } from './NativeAccount'

interface OptimisticProfile {
  readonly displayName?: string
  readonly avatarUrl?: string
  readonly timezone?: string
  readonly titleModelId?: string
}

interface ProfileFieldValues {
  displayName: string
  avatarUrl: string
  timezone: string
}

export function AccountSettingsPage() {
  const scope = useWorkspaceSessionKey()
  return <AccountSettings key={scope} scope={scope} />
}

function AccountSettings({ scope }: { scope: string }) {
  const m = useMessages()
  const native = useNativePanel()
  const router = useRouter()
  const { supportsMultiTeam, supportsPlatformAccount, supportsDeviceSessions } =
    activeEdition.authProvider

  const platformUserQuery = useCurrentUserQuery({ enabled: supportsPlatformAccount })
  const dataPlaneUserQuery = useDataPlaneUserQuery()
  const capabilitiesQuery = useServerCapabilitiesQuery()
  const { teamId } = useCurrentTeamId()
  const session = getAuthSessionVersion()
  const sameWorkspace = () => session === getAuthSessionVersion() && scope === currentWorkspaceSessionKey()
  const teams = activeEdition.useAccountAccess(teamId)
  const SecuritySection = activeEdition.slots.security
  const bots = useBotsQuery({ enabled: false })
  const canReplay = supportsMultiTeam
    ? teams.owner
      && (Boolean(readBotCreation(scope, 'onboarding')) || (bots.isSuccess && !hasEstablishedBot(bots.data.items ?? [])))
    : import.meta.env.DEV

  useTargetAvailability('settings.account.active-devices', supportsDeviceSessions)
  useTargetAvailability('settings.account.dev-onboarding',
    supportsMultiTeam && (teams.isLoading || bots.isLoading) ? undefined : canReplay)

  const updatePlatformUserMutation = useUpdateCurrentUserMutation()
  const updateDataPlaneUserMutation = useUpdateDataPlaneUserMutation()
  const syncTimezone = useSyncWorkspaceTimezoneMutation()

  const [optimistic, setOptimistic] = useState<OptimisticProfile>({})
  const [restartingOnboarding, setRestartingOnboarding] = useState(false)
  const fieldTokensRef = useRef({ displayName: 0, avatarUrl: 0, timezone: 0 })
  const titleModelSaveTokenRef = useRef(0)
  const saveQueueRef = useRef<Promise<void>>(Promise.resolve())

  const primaryQuery = supportsPlatformAccount ? platformUserQuery : dataPlaneUserQuery
  const loadingInitial = primaryQuery.isPending && !primaryQuery.data
  const loadFailed = primaryQuery.isError && !primaryQuery.data

  const platformUser = platformUserQuery.data
  const dataPlaneUser = dataPlaneUserQuery.data

  const serverDisplayName = supportsPlatformAccount
    ? (platformUser?.display_name ?? dataPlaneUser?.display_name ?? '')
    : (dataPlaneUser?.display_name ?? '')
  const serverAvatarUrl = supportsPlatformAccount
    ? (platformUser?.avatar_url ?? dataPlaneUser?.avatar_url ?? '')
    : (dataPlaneUser?.avatar_url ?? '')
  const serverTimezone = supportsPlatformAccount
    ? (platformUser?.timezone || dataPlaneUser?.timezone || 'UTC')
    : (dataPlaneUser?.timezone ?? 'UTC')
  const serverTitleModelId = dataPlaneUser?.title_model_id ?? ''

  const displayName = optimistic.displayName ?? serverDisplayName
  const avatarUrl = optimistic.avatarUrl ?? serverAvatarUrl
  const timezone = optimistic.timezone ?? serverTimezone
  const failedSync = syncTimezone.isError && syncTimezone.variables?.userId === platformUser?.id
    && syncTimezone.variables?.teamId === teamId && syncTimezone.variables?.timezone === timezone
    ? syncTimezone.variables : undefined
  const titleModelId = optimistic.titleModelId ?? serverTitleModelId

  const serverSnapshotRef = useRef<ProfileFieldValues>({
    displayName: serverDisplayName.trim(),
    avatarUrl: serverAvatarUrl.trim(),
    timezone: serverTimezone.trim() || 'UTC',
  })
  const pendingValuesRef = useRef<ProfileFieldValues>({
    displayName: displayName.trim(),
    avatarUrl: avatarUrl.trim(),
    timezone: timezone.trim() || 'UTC',
  })

  useEffect(() => {
    const nextServer: ProfileFieldValues = {
      displayName: serverDisplayName.trim(),
      avatarUrl: serverAvatarUrl.trim(),
      timezone: serverTimezone.trim() || 'UTC',
    }
    serverSnapshotRef.current = nextServer
    if (optimistic.displayName === undefined) {
      pendingValuesRef.current.displayName = nextServer.displayName
    }
    if (optimistic.avatarUrl === undefined) {
      pendingValuesRef.current.avatarUrl = nextServer.avatarUrl
    }
    if (optimistic.timezone === undefined) {
      pendingValuesRef.current.timezone = nextServer.timezone
    }
  }, [
    optimistic.avatarUrl,
    optimistic.displayName,
    optimistic.timezone,
    serverAvatarUrl,
    serverDisplayName,
    serverTimezone,
  ])

  const displayUserId = supportsPlatformAccount
    ? (platformUser?.id || dataPlaneUser?.id || '')
    : (dataPlaneUser?.id || '')
  const displayUsername = supportsPlatformAccount
    ? (platformUser?.username || dataPlaneUser?.username || '')
    : (dataPlaneUser?.username || '')
  const displayEmail = supportsPlatformAccount
    ? (platformUser?.email || dataPlaneUser?.email || '')
    : (dataPlaneUser?.email || '')

  const avatarFallback =
    displayName.trim() || displayUsername || displayEmail || displayUserId || m.settings_user()

  async function persistProfileFields(patch: {
    displayName?: string
    avatarUrl?: string
    timezone?: string
  }): Promise<boolean> {
    if (!sameWorkspace()) return false
    const current = pendingValuesRef.current
    const nextDisplayName =
      patch.displayName !== undefined ? patch.displayName.trim() : current.displayName
    const nextAvatarUrl =
      patch.avatarUrl !== undefined ? patch.avatarUrl.trim() : current.avatarUrl
    const nextTimezone =
      patch.timezone !== undefined ? patch.timezone.trim() || 'UTC' : current.timezone

    if (
      nextDisplayName === current.displayName
      && nextAvatarUrl === current.avatarUrl
      && nextTimezone === current.timezone
      && !(patch.timezone !== undefined && supportsPlatformAccount && !platformUser?.timezone)
    ) {
      return true
    }

    const patchTokens: Partial<Record<keyof ProfileFieldValues, number>> = {}
    if (patch.displayName !== undefined) {
      pendingValuesRef.current.displayName = nextDisplayName
      patchTokens.displayName = ++fieldTokensRef.current.displayName
    }
    if (patch.avatarUrl !== undefined) {
      pendingValuesRef.current.avatarUrl = nextAvatarUrl
      patchTokens.avatarUrl = ++fieldTokensRef.current.avatarUrl
    }
    if (patch.timezone !== undefined) {
      pendingValuesRef.current.timezone = nextTimezone
      patchTokens.timezone = ++fieldTokensRef.current.timezone
    }

    setOptimistic((prev) => ({
      ...prev,
      ...(patch.displayName !== undefined ? { displayName: nextDisplayName } : {}),
      ...(patch.avatarUrl !== undefined ? { avatarUrl: nextAvatarUrl } : {}),
      ...(patch.timezone !== undefined ? { timezone: nextTimezone } : {}),
    }))

    const runSave = async (): Promise<boolean> => {
      // A queued edit can outlive its dialog and the account that submitted it.
      if (!sameWorkspace()) return false
      // Other fields can already be newer on the server (another tab or a
      // later queued edit). Both profile endpoints accept partial updates.
      const payload = {
        ...(patch.displayName !== undefined ? { display_name: nextDisplayName } : {}),
        ...(patch.avatarUrl !== undefined ? { avatar_url: nextAvatarUrl } : {}),
        ...(patch.timezone !== undefined ? { timezone: nextTimezone } : {}),
      }
      try {
        if (supportsPlatformAccount) {
          const save = async () => sameWorkspace() ? updatePlatformUserMutation.mutateAsync(payload) : null
          const saved = patch.timezone !== undefined && platformUser?.id
            ? await withAccountTimezoneLock(platformUser.id, save)
            : await save()
          if (!saved) return false
          if (patchTokens.timezone !== undefined && patchTokens.timezone === fieldTokensRef.current.timezone
            && sameWorkspace() && teamId && saved.id === platformUser?.id) {
            // The account edit has committed. Retrying the workspace must
            // never roll back or resubmit a successful profile change.
            syncTimezone.mutate({ teamId, userId: saved.id, timezone: saved.timezone })
          }
        } else {
          await updateDataPlaneUserMutation.mutateAsync({ teamId, body: payload })
        }
        setOptimistic((prev) => {
          const next = { ...prev }
          if (
            patchTokens.displayName !== undefined
            && patchTokens.displayName === fieldTokensRef.current.displayName
          ) {
            delete next.displayName
          }
          if (
            patchTokens.avatarUrl !== undefined
            && patchTokens.avatarUrl === fieldTokensRef.current.avatarUrl
          ) {
            delete next.avatarUrl
          }
          if (
            patchTokens.timezone !== undefined
            && patchTokens.timezone === fieldTokensRef.current.timezone
          ) {
            delete next.timezone
          }
          return next
        })
        return true
      } catch (error) {
        if (
          patchTokens.displayName !== undefined
          && patchTokens.displayName === fieldTokensRef.current.displayName
        ) {
          pendingValuesRef.current.displayName = serverSnapshotRef.current.displayName
        }
        if (
          patchTokens.avatarUrl !== undefined
          && patchTokens.avatarUrl === fieldTokensRef.current.avatarUrl
        ) {
          pendingValuesRef.current.avatarUrl = serverSnapshotRef.current.avatarUrl
        }
        if (
          patchTokens.timezone !== undefined
          && patchTokens.timezone === fieldTokensRef.current.timezone
        ) {
          pendingValuesRef.current.timezone = serverSnapshotRef.current.timezone
        }
        setOptimistic((prev) => {
          const next = { ...prev }
          if (
            patchTokens.displayName !== undefined
            && patchTokens.displayName === fieldTokensRef.current.displayName
          ) {
            delete next.displayName
          }
          if (
            patchTokens.avatarUrl !== undefined
            && patchTokens.avatarUrl === fieldTokensRef.current.avatarUrl
          ) {
            delete next.avatarUrl
          }
          if (
            patchTokens.timezone !== undefined
            && patchTokens.timezone === fieldTokensRef.current.timezone
          ) {
            delete next.timezone
          }
          return next
        })
        toastApiError(error, m.settings_profileUpdateFailed(), { prefixFallback: true })
        return false
      }
    }

    const resultPromise = saveQueueRef.current.then(runSave)
    saveQueueRef.current = resultPromise.then(
      () => undefined,
      () => undefined,
    )
    return resultPromise
  }

  async function handleTitleModelChange(nextModelId: string) {
    const normalized = nextModelId.trim()
    if (!sameWorkspace() || updateDataPlaneUserMutation.isPending || normalized === titleModelId.trim()) return

    const token = ++titleModelSaveTokenRef.current
    setOptimistic((prev) => ({ ...prev, titleModelId: normalized }))

    try {
      await updateDataPlaneUserMutation.mutateAsync({
        teamId,
        body: { title_model_id: normalized },
      })
      if (token === titleModelSaveTokenRef.current) {
        setOptimistic((prev) => {
          const next = { ...prev }
          delete next.titleModelId
          return next
        })
      }
    } catch (error) {
      if (token === titleModelSaveTokenRef.current) {
        setOptimistic((prev) => {
          const next = { ...prev }
          delete next.titleModelId
          return next
        })
      }
      toastApiError(error, m.settings_profileUpdateFailed(), { prefixFallback: true })
    }
  }

  function handleRetryLoad() {
    if (supportsPlatformAccount) {
      void platformUserQuery.refetch()
    }
    void dataPlaneUserQuery.refetch()
  }

  async function handleRestartOnboarding() {
    if (restartingOnboarding || !canReplay || !sameWorkspace()) return
    setRestartingOnboarding(true)
    let restarted = false
    try {
      if (supportsMultiTeam) {
        if (!replayOnboardingSession(scope)) throw new Error(m.onboarding_restart_failed())
      } else {
        await updateDataPlaneUserMutation.mutateAsync({
          teamId,
          body: { metadata: { onboarding_completed: false } },
        })
        if (scope === currentWorkspaceSessionKey()) restartOnboardingSession(scope)
      }
      await invalidateAccessSessionCache()
      restarted = scope === currentWorkspaceSessionKey()
    } catch (error) {
      toastApiError(error, m.onboarding_restart_failed())
    }
    setRestartingOnboarding(false)
    if (restarted) {
      router.history.replace('/onboarding?step=0')
    }
  }

  const managedTitleModel = !capabilitiesQuery.isPlaceholderData && capabilitiesQuery.data?.managedTitleModel === true
  const titleModelError = capabilitiesQuery.error ?? dataPlaneUserQuery.error
  const loadingTitleModel = capabilitiesQuery.isPending || capabilitiesQuery.isPlaceholderData || dataPlaneUserQuery.isPending

  useTargetAvailability('settings.account.title-model', loadingTitleModel ? undefined : !managedTitleModel)

  function retryTitleModel() {
    if (capabilitiesQuery.isError) void capabilitiesQuery.refetch()
    if (dataPlaneUserQuery.isError) void dataPlaneUserQuery.refetch()
  }

  if (native) {
    if (loadingInitial) return <NativePanel name="account" groups={[]} loading />
    if (loadFailed) return (
      <NativePanel name="account" groups={[settings.group(m.settings_loadUserFailed(),
        settings.action('retry', m.common_retry(), handleRetryLoad, {
          description: resolveApiErrorMessage(primaryQuery.error, m.common_loadFailed()),
        }),
      )]} />
    )
    return (
      <NativeAccount
        displayName={displayName}
        username={displayUsername}
        email={displayEmail}
        avatarUrl={avatarUrl}
        fallback={avatarFallback}
        saveProfile={persistProfileFields}
        userId={displayUserId}
        supportsPlatformAccount={supportsPlatformAccount}
        timezone={timezone}
        timezoneBusy={optimistic.timezone !== undefined || syncTimezone.isPending}
        retryTimezone={failedSync ? () => syncTimezone.mutate(failedSync) : undefined}
        titleModel={managedTitleModel ? undefined : {
          id: titleModelId,
          loading: loadingTitleModel,
          error: titleModelError ? resolveApiErrorMessage(titleModelError, m.common_loadFailed()) : undefined,
          busy: updateDataPlaneUserMutation.isPending,
          retry: retryTitleModel,
          select: handleTitleModelChange,
        }}
        onboarding={canReplay ? {
          label: supportsMultiTeam ? m.onboarding_guide_label() : m.onboarding_restart_label(),
          description: supportsMultiTeam ? m.onboarding_guide_description() : m.onboarding_restart_description(),
          busy: restartingOnboarding,
          restart: handleRestartOnboarding,
        } : undefined}
      />
    )
  }

  return (
    <div className="flex flex-col gap-6">
        {loadingInitial ? (
          <SettingsSection>
            {Array.from({ length: 6 }, (_, idx) => (
              <div
                key={idx}
                className="flex items-center justify-between border-t border-line px-3.5 py-3.5 first:border-t-0"
              >
                <Skeleton className="h-4 w-24 rounded-md" />
                <Skeleton className="h-8 w-56 rounded-xl" />
              </div>
            ))}
          </SettingsSection>
        ) : loadFailed ? (
          <SettingsSection>
            <SettingsRow
              label={m.settings_loadUserFailed()}
              description={resolveApiErrorMessage(primaryQuery.error, m.common_loadFailed())}
              align="start"
            >
              <div className="flex flex-col items-end gap-1.5">
                <Button type="button" variant="secondary" size="xs" onClick={handleRetryLoad}>
                  {m.common_retry()}
                </Button>
                <ErrorCorrelation error={primaryQuery.error} compact />
              </div>
            </SettingsRow>
          </SettingsSection>
        ) : (
          <>
            {/* Card 1: Profile Identity */}
            <ProfileIdentityCard
              avatarUrl={avatarUrl}
              displayName={displayName}
              username={displayUsername}
              email={displayEmail}
              fallback={avatarFallback}
              onSaveAvatar={(nextUrl) => persistProfileFields({ avatarUrl: nextUrl })}
              onSaveDisplayName={(nextName) => persistProfileFields({ displayName: nextName })}
            />

            {/* Card 2: Account Preferences */}
            <TargetScope prefix="settings.account">
              <SettingsSection title={m.settings_preferencesSection()} target="profile">
                <SettingsRow
                  label={m.settings_timezone()}
                  target="timezone"
                >
                  <TimezoneSelect
                    value={timezone}
                    disabled={optimistic.timezone !== undefined || syncTimezone.isPending}
                    aria-label={m.settings_timezone()}
                    placeholder={m.settings_timezonePlaceholder()}
                    variant="quiet"
                    className="max-w-64 max-md:max-w-[220px]"
                    onValueChange={(nextTz) => {
                      void persistProfileFields({ timezone: nextTz || 'UTC' })
                    }}
                  />
                </SettingsRow>
                {failedSync && (
                  <SettingsRow label={m.settings_timezoneWorkspaceSyncFailed()}>
                    <Button type="button" variant="secondary" size="xs" onClick={() => syncTimezone.mutate(failedSync)}>
                      {m.common_retry()}
                    </Button>
                  </SettingsRow>
                )}

                {!managedTitleModel && (
                  <SettingsRow
                    label={m.settings_titleModel()}
                    description={titleModelError
                      ? resolveApiErrorMessage(titleModelError, m.common_loadFailed())
                      : m.settings_titleModelDescription()}
                    target="title-model"
                  >
                    {titleModelError ? (
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        loading={capabilitiesQuery.isFetching || dataPlaneUserQuery.isFetching}
                        onClick={retryTitleModel}
                      >
                        {m.common_retry()}
                      </Button>
                    ) : loadingTitleModel ? (
                      <Skeleton className="h-8 w-24 rounded-xl" />
                    ) : (
                      <ModelSelect
                        value={titleModelId}
                        modelType="chat"
                        aria-label={m.settings_titleModel()}
                        placeholder={m.settings_titleModelPlaceholder()}
                        noneLabel={m.settings_titleModelPlaceholder()}
                        variant="quiet"
                        disabled={updateDataPlaneUserMutation.isPending}
                        className="max-w-64 max-md:max-w-[180px]"
                        onValueChange={(nextModelId) => {
                          void handleTitleModelChange(nextModelId)
                        }}
                      />
                    )}
                  </SettingsRow>
                )}
              </SettingsSection>
            </TargetScope>

            {/* Card 3: Connected IM Accounts */}
            <ConnectedAccountsSection />

            {SecuritySection && <SecuritySection supportsPlatformAccount={supportsPlatformAccount} />}

            {/* Card 5: Session & Account ID (+ Active Devices when supported) */}
            <SessionSection
              userId={displayUserId}
              supportsDeviceSessions={supportsDeviceSessions}
            />

            {canReplay && (
              <TargetScope prefix="settings.account">
                <SettingsSection target="dev-onboarding">
                  <SettingsRow
                    label={supportsMultiTeam ? m.onboarding_guide_label() : m.onboarding_restart_label()}
                    description={supportsMultiTeam ? m.onboarding_guide_description() : m.onboarding_restart_description()}
                    className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
                  >
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      loading={restartingOnboarding}
                      disabled={restartingOnboarding}
                      className="max-md:h-10 max-md:w-full"
                      onClick={() => void handleRestartOnboarding()}
                    >
                      {supportsMultiTeam ? m.onboarding_guide_action() : m.onboarding_restart_action()}
                    </Button>
                  </SettingsRow>
                </SettingsSection>
              </TargetScope>
            )}
          </>
        )}
      </div>
  )
}
