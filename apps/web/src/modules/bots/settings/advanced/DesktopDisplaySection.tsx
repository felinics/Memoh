import { ChevronRight } from 'lucide-react'
import { Suspense, useState } from 'react'
import { toast } from 'sonner'
import {
  Badge,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  InlineLoadingRow,
  SettingsRow,
  SettingsSection,
  Switch,
  TargetScope,
} from '@memohai/ui'
import {
  useBotSettingsQuery,
  useContainerDisplayQuery,
  useUpsertBotSettingsMutation,
} from '@/data'
import { LazyDesktopEmbed } from '@/embeds'
import { type Messages, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

const DISPLAY_POLL_INTERVAL_MS = 10_000

function localizeDisplayUnavailableReason(reason: string | undefined, m: Messages): string {
  const normalized = reason?.trim().toLowerCase() ?? ''
  if (!normalized) return ''
  if (normalized.includes('manager')) return m.chat_display_unavailable_manager()
  if (normalized.includes('container')) return m.chat_display_unavailable_container()
  if (normalized.includes('bundle')) return m.chat_display_unavailable_bundle()
  if (normalized.includes('server') || normalized.includes('vnc')) {
    return m.chat_display_unavailable_server()
  }
  if (normalized.includes('gstreamer') || normalized.includes('encoder')) {
    return m.chat_display_unavailable_encoder()
  }
  if (normalized.includes('disabled') || normalized.includes('not enabled')) {
    return m.chat_display_unavailable_disabled()
  }
  if (normalized.includes('browser')) return m.chat_display_unavailable_browser()
  if (normalized.includes('toolkit')) return m.chat_display_unavailable_toolkit()
  return m.chat_display_unavailable_desktop()
}

export interface DesktopDisplaySectionProps {
  readonly botId: string
  readonly teamId?: string
}

export function DesktopDisplaySection({ botId, teamId }: DesktopDisplaySectionProps) {
  const m = useMessages()
  const settingsQuery = useBotSettingsQuery(botId, undefined, { teamId })
  const displayQuery = useContainerDisplayQuery(botId, {
    teamId,
    refetchInterval: DISPLAY_POLL_INTERVAL_MS,
    refetchIntervalInBackground: false,
  })
  const upsertSettings = useUpsertBotSettingsMutation()

  const [previewOpen, setPreviewOpen] = useState(false)
  const [optimisticEnabled, setOptimisticEnabled] = useState<boolean | null>(null)

  const [prevBotId, setPrevBotId] = useState(botId)
  if (botId !== prevBotId) {
    setPrevBotId(botId)
    setPreviewOpen(false)
    setOptimisticEnabled(null)
  }

  const displayEnabled = optimisticEnabled ?? (settingsQuery.data?.display_enabled ?? false)
  const displayInfo = displayQuery.data
  const showLiveRow = Boolean(displayInfo?.enabled || displayEnabled)

  const displayStatusBadge = (() => {
    if (displayQuery.isLoading && !displayInfo) {
      return { variant: 'neutral' as const, label: m.v15_desktop_statusChecking() }
    }
    if (displayInfo?.running) {
      return { variant: 'ok' as const, label: m.bots_desktop_statusRunning() }
    }
    if (displayInfo?.available === false) {
      return { variant: 'warning' as const, label: m.bots_desktop_statusNotReady() }
    }
    return { variant: 'neutral' as const, label: m.bots_desktop_statusReady() }
  })()

  const liveDescription =
    localizeDisplayUnavailableReason(displayInfo?.unavailable_reason, m)
    || undefined

  async function handleToggleDisplay(nextEnabled: boolean) {
    setOptimisticEnabled(nextEnabled)
    try {
      await upsertSettings.mutateAsync({
        botId,
        teamId,
        body: { display_enabled: nextEnabled },
      })
      await displayQuery.refetch()
      toast.success(
        nextEnabled
          ? m.bots_desktop_desktopEnabledSuccess()
          : m.bots_desktop_desktopDisabledSuccess(),
      )
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    } finally {
      setOptimisticEnabled(null)
    }
  }

  return (
    <TargetScope prefix="bot.advanced">
      <SettingsSection
        title={m.bots_desktop_title()}
        target="desktop"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
      >
        <SettingsRow
          label={m.bots_settings_desktopEnabled()}
          description={m.bots_settings_desktopEnabledDescription()}
        >
          <Switch
            checked={displayEnabled}
            disabled={upsertSettings.isPending || settingsQuery.isLoading}
            onCheckedChange={(checked) => {
              void handleToggleDisplay(checked)
            }}
            aria-label={m.bots_settings_desktopEnabled()}
          />
        </SettingsRow>

        {showLiveRow && (
          <SettingsRow
            onClick={() => setPreviewOpen(true)}
            label={
              <span className="inline-flex flex-wrap items-center gap-2">
                <span>{m.bots_desktop_liveTitle()}</span>
                <Badge variant={displayStatusBadge.variant} size="xs">
                  {displayStatusBadge.label}
                </Badge>
              </span>
            }
            description={liveDescription}
          >
            <ChevronRight size={14} strokeWidth={1.75} className="text-ink-3" aria-hidden />
          </SettingsRow>
        )}
      </SettingsSection>

      <Dialog open={previewOpen} onOpenChange={setPreviewOpen}>
        <DialogContent size="3xl" showClose>
          <DialogHeader>
            <DialogTitle>{m.bots_desktop_liveTitle()}</DialogTitle>
          </DialogHeader>
          <DialogBody>
            {previewOpen && botId && (
              <Suspense
                fallback={
                  <InlineLoadingRow surface="tab" size="md">
                    {m.common_loading()}
                  </InlineLoadingRow>
                }
              >
                <LazyDesktopEmbed
                  key={botId}
                  botId={botId}
                  teamId={teamId}
                  className="h-[70vh] min-h-[460px] rounded-xl border border-line"
                />
              </Suspense>
            )}
          </DialogBody>
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}
