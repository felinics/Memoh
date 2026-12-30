import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  Button,
  ConfirmPopover,
  Input,
  SecretInput,
  Select,
  SettingsRow,
  SettingsSection,
  type SelectOption,
} from '@memohai/ui'
import {
  agentKeys,
  botKeys,
  useBotAgentAccountQuery,
  useBotAgentRuntimeControlsQuery,
  useCurrentTeamId,
  useDeleteBotAgentCredentialMutation,
  useUpdateBotAgentCredentialMutation,
  useUpdateBotAgentMutation,
  useWorkspaceSessionKey,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { AgentQuotaRows } from './AgentQuotaRows'
import { DeviceLoginPanel } from './DeviceLoginPanel'
import {
  BOT_AGENT_RUNTIME_CLAUDE_CODE,
  BOT_AGENT_RUNTIME_CODEX,
  DIRECT_BOT_AGENT_API_KEY_AUTH_KIND,
  DIRECT_BOT_AGENT_AUTH_MODES,
  agentAuthModeDescription,
  agentAuthModeLabel,
  agentDependencyRequirement,
  deviceLoginCopy,
  isAgentAuthMode,
  isDeviceLoginAuthMode,
  isDirectBotAgentRuntime,
  localizeRuntimeControls,
  normalizeBotAgentRuntime,
  readMetadataString,
  type BotAgentItem,
} from './agent-helpers'
import { useAgentDraft } from './use-agent-draft'
import { useDirectAgentOAuth } from './useDirectAgentOAuth'

function AgentCredentialDisconnect({
  disabled,
  onConfirm,
}: {
  readonly disabled?: boolean
  readonly onConfirm: () => Promise<void>
}) {
  const m = useMessages()
  return (
    <ConfirmPopover
      title={m.bots_settings_agentCredentialDisconnectConfirm()}
      cancelLabel={m.common_cancel()}
      confirmLabel={m.bots_settings_agentCredentialDisconnect()}
      destructive
      disabled={disabled}
      onConfirm={onConfirm}
      trigger={
        <Button type="button" variant="secondary" size="sm" disabled={disabled}>
          {m.bots_settings_agentCredentialDisconnect()}
        </Button>
      }
    />
  )
}

export interface SettingsDirectAgentDetailProps {
  readonly botId: string
  readonly teamId?: string
  readonly agent: BotAgentItem
  readonly onAuthorized: () => void
  readonly onMissingDependency: () => void
}

export function SettingsDirectAgentDetail({
  botId,
  teamId,
  agent,
  onAuthorized,
  onMissingDependency,
}: SettingsDirectAgentDetailProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const scope = useWorkspaceSessionKey()
  const updateAgent = useUpdateBotAgentMutation()
  const updateCredential = useUpdateBotAgentCredentialMutation()
  const deleteCredential = useDeleteBotAgentCredentialMutation()

  const agentId = agent.id ?? ''
  const runtime = normalizeBotAgentRuntime(agent.runtime)
  const isCodex = runtime === BOT_AGENT_RUNTIME_CODEX
  const isClaudeCode = runtime === BOT_AGENT_RUNTIME_CLAUDE_CODE
  const agentEnabled = agent.enabled !== false

  const metadataKey = JSON.stringify(agent.metadata ?? {})
  const [syncedMetadataKey, setSyncedMetadataKey] = useState(metadataKey)
  const [auth, setAuth] = useState(() => readMetadataString(agent.metadata, 'auth').trim())
  const fields = useAgentDraft<{ baseUrl: string; model: string }>()
  const draft = fields.drafts[agentId]?.value
  const baseUrl = draft?.baseUrl ?? readMetadataString(agent.metadata, 'base_url')
  const model = draft?.model ?? readMetadataString(agent.metadata, 'model')
  const [permissionMode, setPermissionMode] = useState(() =>
    readMetadataString(agent.metadata, 'permission_mode'),
  )
  const [reasoningEffort, setReasoningEffort] = useState(() =>
    readMetadataString(agent.metadata, 'reasoning_effort'),
  )
  const [credentialSecret, setCredentialSecret] = useState('')

  if (metadataKey !== syncedMetadataKey) {
    setSyncedMetadataKey(metadataKey)
    setAuth(readMetadataString(agent.metadata, 'auth').trim())
    setPermissionMode(readMetadataString(agent.metadata, 'permission_mode'))
    setReasoningEffort(readMetadataString(agent.metadata, 'reasoning_effort'))
  }

  const runtimeSignIn = isDeviceLoginAuthMode(auth)
  const deviceLoginAuth = isDeviceLoginAuthMode(auth) ? auth : undefined
  const loginCopy = deviceLoginCopy(deviceLoginAuth ?? 'chatgpt', m)

  const controlsQuery = useBotAgentRuntimeControlsQuery(botId, agentId, {
    enabled: agentEnabled && Boolean(agentId),
    teamId,
  })
  const defaultModes = localizeRuntimeControls(controlsQuery.data, m)?.modes
  const currentPermissionValue = permissionMode || defaultModes?.current_mode_id || ''
  const defaultMode = defaultModes?.available_modes?.find(
    (item) => item.id === currentPermissionValue,
  )

  const runtimeAccountQuery = useBotAgentAccountQuery(botId, agentId, {
    enabled: agentEnabled && runtimeSignIn && Boolean(agentId),
    teamId,
  })

  async function refreshAgent() {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: agentKeys.list(resolvedTeamId, botId) }),
      queryClient.invalidateQueries({ queryKey: agentKeys.detail(resolvedTeamId, botId, agentId) }),
      queryClient.invalidateQueries({ queryKey: agentKeys.account(resolvedTeamId, botId, agentId) }),
      queryClient.invalidateQueries({ queryKey: agentKeys.models(resolvedTeamId, botId, agentId) }),
      queryClient.invalidateQueries({
        queryKey: agentKeys.runtimeControls(resolvedTeamId, botId, agentId),
      }),
      queryClient.invalidateQueries({ queryKey: botKeys.settings(resolvedTeamId, botId) }),
    ])
    onAuthorized()
  }

  const oauth = useDirectAgentOAuth({
    botId,
    botAgentId: agentId,
    teamId,
    runtime,
    failureMessage: loginCopy.failed,
    onSuccess: async () => {
      await refreshAgent()
      toast.success(loginCopy.success)
    },
    onError: ({ details, message, dependencyMissing }) => {
      if (dependencyMissing && agentDependencyRequirement(agent)) {
        onMissingDependency()
        return
      }
      toastApiError(details, message || loginCopy.failed)
    },
  })

  const credentialConnected = runtimeSignIn
    ? agentEnabled && Boolean(runtimeAccountQuery.data?.signed_in)
    : Boolean(agent.agent_credential_id)
  const accountConnected = credentialConnected || oauth.authorized
  const authModeLocked = accountConnected || oauth.devicePending

  const accountNote = !agentEnabled
    ? m.bots_agent_enableToSignIn()
    : !runtimeSignIn || runtimeAccountQuery.data
      ? undefined
      : runtimeAccountQuery.error
        ? formatLocalizedApiError(runtimeAccountQuery.error, m.bots_agent_signInCheckFailed(), { m })
            .message
        : m.bots_agent_checkingSignIn()

  const authOptions: SelectOption[] = (
    isDirectBotAgentRuntime(runtime) ? DIRECT_BOT_AGENT_AUTH_MODES[runtime] : []
  ).map((value) => ({
    value,
    label: agentAuthModeLabel(value, m),
  }))

  const authDescription = agentAuthModeDescription(isAgentAuthMode(auth) ? auth : 'api_key', m)

  const baseUrlPlaceholder = isCodex
    ? 'https://api.openai.com/v1'
    : isClaudeCode
      ? 'https://api.anthropic.com'
      : ''

  async function commitConfig(overrides?: {
    readonly auth?: string
    readonly baseUrl?: string
    readonly model?: string
    readonly permissionMode?: string
    readonly reasoningEffort?: string
  }): Promise<boolean> {
    if (!agentId) return false
    const nextAuth = overrides?.auth ?? auth
    const nextBaseUrl = overrides?.baseUrl ?? baseUrl
    const nextModel = overrides?.model ?? model
    const nextPermissionMode = overrides?.permissionMode ?? permissionMode
    const nextReasoningEffort = overrides?.reasoningEffort ?? reasoningEffort

    const metadata: Record<string, unknown> = {
      ...agent.metadata,
      provider: runtime,
      auth: nextAuth,
    }
    if (nextPermissionMode) metadata.permission_mode = nextPermissionMode
    if (nextBaseUrl.trim()) metadata.base_url = nextBaseUrl.trim()
    else delete metadata.base_url
    if (nextModel.trim()) metadata.model = nextModel.trim()
    else delete metadata.model
    if (!isClaudeCode && nextReasoningEffort.trim()) {
      metadata.reasoning_effort = nextReasoningEffort.trim()
    } else {
      delete metadata.reasoning_effort
    }

    if (!draft && JSON.stringify(metadata) === JSON.stringify(agent.metadata ?? {})) {
      return true
    }

    try {
      await updateAgent.mutateAsync({
        botId,
        agentId,
        teamId,
        scope,
        body: { metadata },
      })
      await refreshAgent()
      return true
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
      return false
    }
  }

  function commitFields() {
    void fields.commit(agentId, commitConfig)
  }

  async function handleAuthModeChange(nextAuth: string) {
    if (authModeLocked || !nextAuth || nextAuth === auth) return
    const previous = auth
    setAuth(nextAuth)
    setCredentialSecret('')
    oauth.reset()
    if (!(await commitConfig({ auth: nextAuth }))) {
      setAuth(previous)
    }
  }

  async function handleDefaultPermissionChange(nextMode: string) {
    if (!nextMode || nextMode === currentPermissionValue) return
    const previous = permissionMode
    setPermissionMode(nextMode)
    if (!(await commitConfig({ permissionMode: nextMode }))) {
      setPermissionMode(previous)
    }
  }

  async function handleSaveCredential() {
    const secret = credentialSecret.trim()
    if (!secret || !agentId || !isDirectBotAgentRuntime(runtime) || updateCredential.isPending) {
      return
    }
    try {
      await updateCredential.mutateAsync({
        botId,
        agentId,
        teamId,
        body: {
          auth_kind: DIRECT_BOT_AGENT_API_KEY_AUTH_KIND[runtime],
          secret: { api_key: secret },
        },
      })
      setCredentialSecret('')
      await refreshAgent()
      toast.success(m.bots_settings_agentCredentialSaved())
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleDisconnectCredential() {
    if (!agentId) return
    try {
      await deleteCredential.mutateAsync({ botId, agentId, teamId })
      oauth.reset()
      await refreshAgent()
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleStartDeviceLogin() {
    if (!agentEnabled) return
    const result = await oauth.authorizeDevice()
    if (result.ok) return
    if (result.dependencyMissing && agentDependencyRequirement(agent)) {
      onMissingDependency()
    } else if (result.error || result.errorDetails) {
      toastApiError(result.errorDetails, result.error || loginCopy.failed)
    }
  }

  const permissionOptions: SelectOption[] = (defaultModes?.available_modes ?? [])
    .filter((mode): mode is typeof mode & { id: string } => Boolean(mode.id))
    .map((mode) => ({
      value: mode.id,
      triggerLabel: mode.name || mode.id,
      label: (
        <span className={mode.warning ? 'text-status-warning' : undefined}>
          {mode.name || mode.id}
        </span>
      ),
    }))

  return (
    <div className="space-y-5">
      <SettingsSection title={m.bots_agent_runtimeSetup()}>
        <SettingsRow
          first
          label={m.bots_agent_authMode()}
          description={authDescription}
          stack="sm"
        >
          <Select
            variant="field"
            label={m.bots_agent_authMode()}
            value={auth}
            placeholder={auth || m.bots_settings_notSet()}
            options={authOptions}
            disabled={authModeLocked || updateAgent.isPending}
            onValueChange={(value) => {
              void handleAuthModeChange(value)
            }}
            className="@[420px]/settings-card:w-48"
            width="w-[220px]"
          />
        </SettingsRow>

        {auth === 'api_key' && (
          <SettingsRow
            label={m.bots_agent_apiKey()}
            description={m.bots_agent_apiKeyDescription()}
            stack="always"
          >
            <div className="flex w-full flex-col gap-2 @[420px]/settings-card:flex-row @[420px]/settings-card:items-center">
              <div
                className="min-w-0 flex-1"
                onKeyDown={(event) => {
                  if (event.nativeEvent.isComposing || event.keyCode === 229) return
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    void handleSaveCredential()
                  }
                }}
              >
                <SecretInput
                  value={credentialSecret}
                  onChange={setCredentialSecret}
                  placeholder={m.bots_settings_agentCredentialSecretPlaceholder()}
                  aria-label={m.bots_agent_apiKey()}
                  disabled={updateCredential.isPending}
                />
              </div>
              <div className="flex shrink-0 flex-wrap items-center gap-2">
                <Button
                  type="button"
                  variant="primary"
                  size="sm"
                  loading={updateCredential.isPending}
                  disabled={!credentialSecret.trim()}
                  onClick={() => {
                    void handleSaveCredential()
                  }}
                >
                  {credentialConnected
                    ? m.bots_settings_agentCredentialReplace()
                    : m.bots_settings_agentCredentialSave()}
                </Button>
                {credentialConnected && (
                  <AgentCredentialDisconnect
                    disabled={updateCredential.isPending || deleteCredential.isPending}
                    onConfirm={handleDisconnectCredential}
                  />
                )}
              </div>
            </div>
          </SettingsRow>
        )}

        {baseUrlPlaceholder && auth === 'api_key' && (
          <SettingsRow label={m.common_baseUrl()} stack="sm">
            <Input
              value={baseUrl}
              onValueChange={(value) => fields.edit(agentId, { model, baseUrl: value })}
              placeholder={baseUrlPlaceholder}
              aria-label={m.common_baseUrl()}
              className="@[420px]/settings-card:w-64"
              onBlur={commitFields}
              onKeyDown={(event) => {
                if (event.nativeEvent.isComposing || event.keyCode === 229) return
                if (event.key === 'Enter') {
                  event.preventDefault()
                  commitFields()
                }
              }}
            />
          </SettingsRow>
        )}

        <SettingsRow
          label={m.bots_agent_defaultModel()}
          description={m.bots_agent_defaultModelDescription()}
          stack="sm"
        >
          <Input
            value={model}
            onValueChange={(value) => fields.edit(agentId, { baseUrl, model: value })}
            placeholder={m.bots_agent_defaultModelPlaceholder()}
            aria-label={m.bots_agent_defaultModel()}
            className="@[420px]/settings-card:w-64"
            onBlur={commitFields}
            onKeyDown={(event) => {
              if (event.nativeEvent.isComposing || event.keyCode === 229) return
              if (event.key === 'Enter') {
                event.preventDefault()
                commitFields()
              }
            }}
          />
        </SettingsRow>

        {defaultModes?.supported && permissionOptions.length > 0 && (
          <SettingsRow
            label={m.bots_agent_defaultPermissionMode()}
            description={m.bots_agent_defaultPermissionModeDescription()}
            stack="sm"
          >
            <Select
              variant="field"
              label={m.bots_agent_defaultPermissionMode()}
              value={currentPermissionValue}
              placeholder={currentPermissionValue || m.bots_settings_notSet()}
              display={defaultMode?.name || defaultMode?.id}
              options={permissionOptions}
              disabled={updateAgent.isPending}
              onValueChange={(value) => {
                void handleDefaultPermissionChange(value)
              }}
              className="@[420px]/settings-card:w-48"
              width="w-[240px]"
            />
          </SettingsRow>
        )}
      </SettingsSection>

      {deviceLoginAuth && (
        <SettingsSection title={m.bots_agent_account()}>
          <DeviceLoginPanel
            auth={deviceLoginAuth}
            authorized={accountConnected}
            account={runtimeSignIn ? runtimeAccountQuery.data?.email : undefined}
            note={accountNote}
            disabled={!agentEnabled}
            authorizing={oauth.authorizing}
            deviceLogin={oauth.devicePending ? oauth.deviceLogin : null}
            submitting={oauth.submitting}
            error={oauth.error}
            errorDetails={oauth.errorDetails}
            onConnect={() => {
              void handleStartDeviceLogin()
            }}
            onCancel={() => {
              void oauth.cancelDevice()
            }}
            onSubmitCode={(code) => {
              void oauth.submitCode(code)
            }}
          >
            {accountConnected && (
              <AgentCredentialDisconnect
                disabled={oauth.authorizing || deleteCredential.isPending}
                onConfirm={handleDisconnectCredential}
              />
            )}
          </DeviceLoginPanel>

          {agent.reports_quota && accountConnected && !oauth.devicePending && agentId && (
            <AgentQuotaRows botId={botId} botAgentId={agentId} teamId={teamId} />
          )}
        </SettingsSection>
      )}
    </div>
  )
}
