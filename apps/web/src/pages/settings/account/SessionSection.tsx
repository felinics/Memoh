import { useRouter } from '@tanstack/react-router'
import {
  Button,
  ConfirmPopover,
  InlineCopyText,
  SettingsRow,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import { useContext } from 'react'
import { toast } from 'sonner'
import { activeEdition } from '@/editions'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { useMessages } from '@/infra/i18n'
import { useConfirmedLogout, useExitDescription } from '@/shared/routing/use-confirmed-logout'

export interface SessionSectionProps {
  readonly userId: string
  readonly supportsDeviceSessions: boolean
}

export function useAccountLogout() {
  const router = useRouter()

  const { hasChanges } = useContext(FileEditGuard)
  const logoutMutation = useConfirmedLogout()

  async function handleLogout() {
    if (!await logoutMutation.confirm()) return
    router.history.replace(activeEdition.authProvider.loginPath || '/login')
  }

  const description = useExitDescription({ unsavedFiles: hasChanges(), isLogout: true })
  return { handleLogout, description, isPending: logoutMutation.isPending }
}

export function SessionSection({ userId, supportsDeviceSessions }: SessionSectionProps) {
  const m = useMessages()
  const Devices = activeEdition.slots.devices
  const { handleLogout, description, isPending } = useAccountLogout()
  return (
    <TargetScope prefix="settings.account">
      <div className="space-y-6">
        <SettingsSection title={m.settings_sessionSection()} target="session">
        {userId && (
          <SettingsRow label={m.settings_userID()} className="max-md:gap-3">
            <InlineCopyText
              value={userId}
              copyLabel={m.common_copy()}
              copiedLabel={m.common_copied()}
              onCopyResult={(ok) => {
                if (ok) toast.success(m.common_copied())
              }}
              className="max-w-[16rem] text-[12.5px] max-md:max-w-[12rem]"
            >
              {userId}
            </InlineCopyText>
          </SettingsRow>
        )}

        <SettingsRow target="logout" label={m.auth_logout()}>
          <ConfirmPopover
            title={m.auth_logout()}
            description={description}
            cancelLabel={m.common_cancel()}
            confirmLabel={m.auth_logout()}
            destructive
            onConfirm={handleLogout}
            trigger={
              <Button type="button" variant="secondary" size="sm" disabled={isPending}>
                {m.auth_logout()}
              </Button>
            }
          />
        </SettingsRow>
      </SettingsSection>

      {supportsDeviceSessions && Devices && <Devices />}
      </div>
    </TargetScope>
  )
}
