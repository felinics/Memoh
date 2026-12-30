import {
  Button,
  CalloutBanner,
  ConfirmPopover,
  CopyField,
  DetailSubView,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  InlineLoadingRow,
  SettingsRow,
  SettingsSection,
  StatusDot,
  Switch,
  cn,
} from '@memohai/ui'
import { ChevronRight } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  getApiBase,
  getPublicOrigin,
  useBotChannelQuery,
  useCreateChannelWebhookEndpointMutation,
  useDeleteBotChannelMutation,
  useServerSyncedState,
  useUpdateBotChannelStatusMutation,
  useUpsertBotChannelMutation,
} from '@/data'
import { getLocationOrigin } from '@/infra/browser-host'
import { webEnv } from '@/infra/env'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { ChannelIcon } from '@/shared/icons'
import { SchemaField } from '@/shared/schema-field'
import {
  isChannelHydratingCredentials,
  orderChannelSchemaFields,
  resolveChannelDisplayName,
  type BotChannelItem,
  type ChannelConfig,
} from './types'
import { useLineWebhookPublicBase } from './webhook-public-base'
import { WeixinQrLogin } from './WeixinQrLogin'

export interface ChannelDetailViewProps {
  readonly botId: string
  readonly teamId?: string
  readonly channelItem: BotChannelItem
  readonly onBack: () => void
  readonly onSaved: () => void
  readonly onDeleted: () => void
}

type PendingAction = '' | 'save' | 'toggle' | 'delete' | 'webhook'

function resolveDefaultWebhookBase(): string {
  const candidates = [
    webEnv.webhookPublicBaseUrl,
    webEnv.apiPublicUrl,
    getApiBase(),
    webEnv.apiUrl,
    getPublicOrigin(),
    getLocationOrigin(),
  ]
  for (const raw of candidates) {
    const trimmed = raw?.trim()
    if (!trimmed) continue
    if (/^https?:\/\//i.test(trimmed)) {
      return trimmed.replace(/\/+$/, '')
    }
    const origin = (getPublicOrigin() || getLocationOrigin()).replace(/\/+$/, '')
    if (origin) {
      const normalizedPath = trimmed.startsWith('/') ? trimmed : `/${trimmed}`
      return `${origin}${normalizedPath}`.replace(/\/+$/, '')
    }
    return trimmed.replace(/\/+$/, '')
  }
  return ''
}

function extractSavedId(result: unknown): string {
  if (result && typeof result === 'object' && 'id' in result) {
    const id = (result as { id?: unknown }).id
    if (typeof id === 'string') return id.trim()
  }
  return ''
}

function extractDisabled(result: unknown): boolean | undefined {
  if (result && typeof result === 'object' && 'disabled' in result) {
    const disabled = (result as { disabled?: unknown }).disabled
    if (typeof disabled === 'boolean') return disabled
  }
  return undefined
}

export function ChannelDetailView({
  botId,
  teamId,
  channelItem,
  onBack,
  onSaved,
  onDeleted,
}: ChannelDetailViewProps) {
  const m = useMessages()
  const platformType = String(channelItem.meta.type || '').trim()
  const isWeixin = platformType === 'weixin'
  const isEditMode = channelItem.configured
  const channelTitle = resolveChannelDisplayName(
    channelItem.meta.type,
    channelItem.meta.display_name,
    m,
  )

  const needsDetailHydration =
    isEditMode && !isWeixin && channelItem.config != null && channelItem.config.credentials === undefined
  const detailQuery = useBotChannelQuery(botId, platformType, {
    enabled: needsDetailHydration,
    teamId,
  })

  const effectiveConfig: ChannelConfig | null =
    channelItem.config?.credentials !== undefined
      ? channelItem.config
      : (detailQuery.data ?? channelItem.config)

  const hydrationFailed = needsDetailHydration && detailQuery.isError
  const isHydratingCredentials =
    !isWeixin && !hydrationFailed && isChannelHydratingCredentials(channelItem, effectiveConfig)

  const upsertChannel = useUpsertBotChannelMutation()
  const updateChannelStatus = useUpdateBotChannelStatusMutation()
  const deleteChannel = useDeleteBotChannelMutation()
  const setWebhookEndpoint = useCreateChannelWebhookEndpointMutation()

  const [action, setAction] = useState<PendingAction>('')
  const [advancedOpen, setAdvancedOpen] = useState(false)
  const [lastSavedConfigId, setLastSavedConfigId] = useState('')
  const [disabledOverride, setDisabledOverride] = useState<{
    readonly forServerValue: boolean
    readonly value: boolean
  } | null>(null)

  const isBusy = action !== ''
  const serverDisabled = effectiveConfig?.disabled ?? false
  const currentDisabled =
    disabledOverride && disabledOverride.forServerValue === serverDisabled
      ? disabledOverride.value
      : serverDisabled

  const orderedFields = orderChannelSchemaFields(channelItem.meta.config_schema?.fields)
  const requiredFields = orderedFields.filter(([, field]) => field.required)
  const optionalFields = orderedFields.filter(([, field]) => !field.required)

  const {
    form: credentials,
    setField: setCredentialField,
    isDirty: rawDirty,
    markClean: markCredentialsClean,
  } = useServerSyncedState<
    {
      readonly item: BotChannelItem
      readonly config: ChannelConfig | null
      readonly hydrating: boolean
    },
    Record<string, unknown>
  >({
    source: { item: channelItem, config: effectiveConfig, hydrating: isHydratingCredentials },
    identity: (src) => `${botId}:${platformType}:${src.hydrating ? 'hydrating' : 'ready'}`,
    server: (src) => {
      const schema = src.item.meta.config_schema?.fields ?? {}
      const existing = src.config?.credentials ?? {}
      const next: Record<string, unknown> = {}
      for (const [key, field] of Object.entries(schema)) {
        if (key === 'status' || key === 'disabled') continue
        next[key] =
          existing[key] !== undefined ? existing[key] : field.type === 'bool' ? undefined : ''
      }
      return next
    },
    onSync: (hardReset) => {
      if (hardReset) {
        setAdvancedOpen(false)
      }
    },
  })

  const isFormDirty = !isWeixin && !isHydratingCredentials && rawDirty

  const currentInboundMode = String(
    credentials.inboundMode ?? credentials.inbound_mode ?? '',
  )
    .trim()
    .toLowerCase()
  const isFeishuWebhook = platformType === 'feishu' && currentInboundMode === 'webhook'
  const isWechatOA = platformType === 'wechatoa'
  const isLineWebhook = platformType === 'line'
  const { publicBase: lineWebhookPublicBase, warningMessage: lineWebhookBaseWarning } =
    useLineWebhookPublicBase(isLineWebhook, teamId)

  const showWebhookCallback = isFeishuWebhook || isWechatOA || isLineWebhook
  const webhookConfigId = String(effectiveConfig?.id || lastSavedConfigId || '').trim()

  const webhookCallbackHint = isLineWebhook
    ? m.bots_channels_lineWebhookCallbackHint()
    : isWechatOA
      ? m.bots_channels_wechatOAWebhookCallbackHint()
      : m.bots_channels_webhookCallbackHint()

  const webhookCallbackPending =
    isLineWebhook && webhookConfigId && !lineWebhookPublicBase.url
      ? m.bots_channels_webhookCallbackPublicBasePending()
      : m.bots_channels_webhookCallbackPending()

  let webhookCallbackUrl = ''
  if (showWebhookCallback && webhookConfigId) {
    if (isLineWebhook) {
      if (lineWebhookPublicBase.url) {
        webhookCallbackUrl = `${lineWebhookPublicBase.url}/channels/line/webhook/${encodeURIComponent(webhookConfigId)}`
      }
    } else {
      const base = resolveDefaultWebhookBase()
      if (base) {
        webhookCallbackUrl = `${base}/channels/${encodeURIComponent(platformType)}/webhook/${encodeURIComponent(webhookConfigId)}`
      }
    }
  }

  function handleCredentialChange(key: string, value: unknown) {
    setCredentialField(key, value ?? '')
  }

  function validateRequired(): boolean {
    const existingCreds = effectiveConfig?.credentials ?? {}
    for (const [key, field] of requiredFields) {
      const val = credentials[key]
      const isSecret = field.type === 'secret' || Boolean(field.secret)
      const hadServerValue = existingCreds[key] !== undefined && existingCreds[key] !== ''
      const isUntouchedRedactedSecret =
        isEditMode && isSecret && !hadServerValue && (val === '' || val === undefined || val === null)
      if (isUntouchedRedactedSecret) continue

      const isEmpty =
        val === undefined || val === null || (typeof val === 'string' && val.trim() === '')
      if (isEmpty) {
        toast.error(m.bots_channels_requiredField({ field: field.title || key }))
        return false
      }
    }

    if (isFeishuWebhook) {
      const encryptKey = String(credentials.encryptKey || credentials.encrypt_key || '').trim()
      const verificationToken = String(
        credentials.verificationToken || credentials.verification_token || '',
      ).trim()
      if (!encryptKey && !verificationToken) {
        toast.error(m.bots_channels_feishuWebhookSecretRequired())
        return false
      }
    }

    return true
  }

  async function handleSave() {
    if (!validateRequired()) return
    setAction('save')
    try {
      const schemaFields = channelItem.meta.config_schema?.fields ?? {}
      const preservedExtraCreds: Record<string, unknown> = {}
      const existingCreds = effectiveConfig?.credentials ?? {}
      for (const [key, value] of Object.entries(existingCreds)) {
        if (key === 'status' || key === 'disabled' || key in schemaFields) continue
        if (value !== '' && value !== undefined && value !== null) {
          preservedExtraCreds[key] = value
        }
      }

      const cleanCreds: Record<string, unknown> = { ...preservedExtraCreds }
      for (const [key, value] of Object.entries(credentials)) {
        if (key === 'status' || key === 'disabled') continue
        if (value === '' || value === undefined || value === null) continue
        cleanCreds[key] = value
      }

      const result = await upsertChannel.mutateAsync({
        botId,
        platform: platformType,
        teamId,
        body: {
          credentials: cleanCreds,
          disabled: currentDisabled,
        },
      })
      const savedId = extractSavedId(result)
      if (savedId) {
        setLastSavedConfigId(savedId)
      }
      markCredentialsClean()
      toast.success(m.bots_channels_saveSuccess())
      onSaved()
    } catch (error) {
      toastApiError(error, m.bots_channels_saveFailed(), { prefixFallback: true })
    } finally {
      setAction('')
    }
  }

  async function handleToggleDisabled(nextEnabled: boolean) {
    const nextDisabled = !nextEnabled
    setDisabledOverride({ forServerValue: serverDisabled, value: nextDisabled })
    setAction('toggle')
    try {
      const result = await updateChannelStatus.mutateAsync({
        botId,
        platform: platformType,
        teamId,
        body: { disabled: nextDisabled },
      })
      const confirmed = extractDisabled(result) ?? nextDisabled
      setDisabledOverride({ forServerValue: serverDisabled, value: confirmed })
      toast.success(m.bots_channels_saveSuccess())
      onSaved()
    } catch (error) {
      setDisabledOverride(null)
      toastApiError(error, m.bots_channels_saveFailed(), { prefixFallback: true })
    } finally {
      setAction('')
    }
  }

  async function handleDelete() {
    setAction('delete')
    try {
      await deleteChannel.mutateAsync({
        botId,
        platform: platformType,
        teamId,
      })
      setLastSavedConfigId('')
      toast.success(m.bots_channels_deleteSuccess())
      onDeleted()
    } catch (error) {
      toastApiError(error, m.bots_channels_deleteFailed(), { prefixFallback: true })
    } finally {
      setAction('')
    }
  }

  async function handleSetLineWebhookEndpoint() {
    if (!webhookCallbackUrl) return
    if (isFormDirty) {
      toast.error(m.bots_channels_lineWebhookSaveFirst())
      return
    }
    setAction('webhook')
    try {
      await setWebhookEndpoint.mutateAsync({
        botId,
        platform: platformType,
        teamId,
        body: { endpoint: webhookCallbackUrl },
      })
      toast.success(m.bots_channels_lineWebhookSetSuccess())
    } catch (error) {
      toastApiError(error, m.bots_channels_lineWebhookSetFailed(), { prefixFallback: true })
    } finally {
      setAction('')
    }
  }

  return (
    <DetailSubView
      backLabel={m.bots_channels_title()}
      onBack={onBack}
      dirty={isFormDirty}
      unsavedTitle={m.common_unsaved()}
      unsavedDescription={m.mcp_unsavedChangesDesc()}
      unsavedConfirmLabel={m.mcp_discardAndSwitch()}
      unsavedCancelLabel={m.mcp_keepEditing()}
    >
      <div className="space-y-5 md:space-y-7">
        <SettingsSection>
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2.5 px-3.5 py-3.5 @[420px]/settings-card:flex-nowrap">
            <div className="flex min-w-0 flex-1 items-center gap-3">
              <span className="flex size-10 shrink-0 items-center justify-center rounded-full bg-rail">
                <ChannelIcon channel={platformType} size="1.4em" />
              </span>
              <div className="min-w-0 flex-1">
                <h2 className="truncate text-[14.5px] font-semibold text-ink">
                  {channelTitle}
                </h2>
                {isEditMode && (
                  <p
                    className={cn(
                      'mt-0.5 flex items-center gap-1.5 text-[12px]',
                      currentDisabled ? 'text-ink-3' : 'text-status-ok',
                    )}
                  >
                    <StatusDot status={currentDisabled ? 'neutral' : 'ok'} size="xs" />
                    <span>
                      {currentDisabled
                        ? m.bots_channels_statusInactive()
                        : m.bots_channels_statusActive()}
                    </span>
                  </p>
                )}
              </div>
            </div>

            {isEditMode && (
              <div className="shrink-0 @[420px]/settings-card:order-2">
                <Switch
                  checked={!currentDisabled}
                  disabled={isBusy || isHydratingCredentials || hydrationFailed}
                  aria-label={
                    currentDisabled
                      ? m.bots_channels_actionEnable()
                      : m.bots_channels_actionDisable()
                  }
                  onCheckedChange={(checked) => {
                    void handleToggleDisabled(checked)
                  }}
                />
              </div>
            )}

            {!isWeixin && (
              <div className="flex basis-full items-center gap-2.5 @[420px]/settings-card:contents">
                {isFormDirty && (
                  <span className="shrink-0 text-[12px] text-ink-3 @[420px]/settings-card:order-1">
                    {m.common_unsaved()}
                  </span>
                )}
                <Button
                  variant="primary"
                  size="sm"
                  disabled={
                    (!isFormDirty && isEditMode)
                    || isBusy
                    || isHydratingCredentials
                    || hydrationFailed
                  }
                  loading={action === 'save'}
                  className="flex-1 @[420px]/settings-card:order-3 @[420px]/settings-card:flex-none"
                  onClick={() => {
                    void handleSave()
                  }}
                >
                  {action === 'save' ? m.bots_channels_verifying() : m.bots_settings_save()}
                </Button>
              </div>
            )}
          </div>
        </SettingsSection>

        {isWeixin ? (
          <WeixinQrLogin botId={botId} teamId={teamId} onLoginSuccess={onSaved} />
        ) : hydrationFailed ? (
          <CalloutBanner
            tone="danger"
            title={m.common_loadFailed()}
            description={formatLocalizedApiError(detailQuery.error, m.common_loadFailed(), { m }).message}
            details={<ErrorCorrelation error={detailQuery.error} compact />}
            action={
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={() => {
                  void detailQuery.refetch()
                }}
              >
                {m.common_retry()}
              </Button>
            }
          />
        ) : isHydratingCredentials ? (
          <SettingsSection title={m.bots_channels_credentials()}>
            <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
          </SettingsSection>
        ) : (
          <>
            {showWebhookCallback && (
              <SettingsSection title={m.bots_channels_webhookCallback()}>
                <div className="space-y-3 px-4 py-3.5">
                  <p className="text-[12.5px] leading-relaxed text-ink-3">
                    {webhookCallbackHint}
                  </p>
                  {lineWebhookBaseWarning && (
                    <p className="text-[12.5px] leading-relaxed text-status-warning">
                      {lineWebhookBaseWarning}
                    </p>
                  )}
                  {webhookCallbackUrl ? (
                    <div className="flex flex-col gap-2 @[420px]/pane:flex-row @[420px]/pane:items-center">
                      <CopyField
                        value={webhookCallbackUrl}
                        copyLabel={m.common_copy()}
                        copiedLabel={m.common_copied()}
                        onCopy={() => toast.success(m.common_copied())}
                        className="min-w-0 @[420px]/pane:flex-1"
                      />
                      {isLineWebhook && (
                        <Button
                          variant="secondary"
                          size="sm"
                          shape="rounded"
                          className="w-full shrink-0 @[420px]/pane:w-auto"
                          disabled={isBusy}
                          loading={action === 'webhook'}
                          onClick={() => {
                            void handleSetLineWebhookEndpoint()
                          }}
                        >
                          {action === 'webhook'
                            ? m.bots_channels_lineWebhookSetting()
                            : m.bots_channels_lineWebhookSet()}
                        </Button>
                      )}
                    </div>
                  ) : (
                    <p className="text-[12.5px] italic text-ink-3">
                      {webhookCallbackPending}
                    </p>
                  )}
                  {isLineWebhook && (
                    <p className="text-[12px] leading-relaxed text-ink-3">
                      {m.bots_channels_linePublicMediaLimit()}
                    </p>
                  )}
                </div>
              </SettingsSection>
            )}

            {(requiredFields.length > 0 || isFeishuWebhook) && (
              <SettingsSection title={m.bots_channels_credentials()}>
                {isFeishuWebhook && (
                  <p className="border-b border-line px-4 py-3 text-[12.5px] leading-relaxed text-status-warning">
                    {m.bots_channels_feishuWebhookSecurityHint()}
                  </p>
                )}
                {requiredFields.map(([key, field]) => (
                  <SchemaField
                    key={key}
                    field={field}
                    fieldKey={key}
                    idPrefix={`channel-field-${platformType}`}
                    value={credentials[key]}
                    secretSaved={isEditMode && (field.type === 'secret' || Boolean(field.secret))}
                    disabled={isBusy}
                    onChange={(nextValue) => handleCredentialChange(key, nextValue)}
                  />
                ))}
              </SettingsSection>
            )}

            {optionalFields.length > 0 && (
              <>
                <SettingsSection>
                  <SettingsRow label={m.bots_channels_advancedTitle()} onClick={() => setAdvancedOpen(true)}>
                    <ChevronRight size={16} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />
                  </SettingsRow>
                </SettingsSection>

                <Dialog open={advancedOpen} onOpenChange={setAdvancedOpen}>
                  <DialogContent size="lg" showClose>
                    <DialogHeader>
                      <DialogTitle>{m.bots_channels_advancedTitle()}</DialogTitle>
                    </DialogHeader>
                    <DialogBody>
                      <SettingsSection>
                        {optionalFields.map(([key, field]) => (
                          <SchemaField
                            key={key}
                            field={field}
                            fieldKey={key}
                            idPrefix={`channel-field-${platformType}`}
                            value={credentials[key]}
                            secretSaved={
                              isEditMode && (field.type === 'secret' || Boolean(field.secret))
                            }
                            disabled={isBusy}
                            onChange={(nextValue) => handleCredentialChange(key, nextValue)}
                          />
                        ))}
                      </SettingsSection>
                    </DialogBody>
                  </DialogContent>
                </Dialog>
              </>
            )}
          </>
        )}

        {isEditMode && (
          <SettingsSection title={m.bots_channels_dangerZone()}>
            <SettingsRow
              first
              stack="sm"
              label={m.common_delete()}
              description={m.bots_channels_deleteWarning()}
            >
              <ConfirmPopover
                title={m.bots_channels_deleteTitle()}
                description={m.bots_channels_deleteConfirm()}
                cancelLabel={m.common_cancel()}
                confirmLabel={m.common_delete()}
                destructive
                loading={action === 'delete'}
                onConfirm={handleDelete}
                trigger={
                  <Button
                    variant="danger"
                    size="sm"
                    className="w-full @[420px]/settings-card:w-auto max-md:h-10"
                    disabled={isBusy || isHydratingCredentials}
                    loading={action === 'delete'}
                  >
                    {m.common_delete()}
                  </Button>
                }
              />
            </SettingsRow>
          </SettingsSection>
        )}
      </div>
    </DetailSubView>
  )
}
