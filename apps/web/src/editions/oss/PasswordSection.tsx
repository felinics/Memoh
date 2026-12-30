import { useState } from 'react'
import { Button, SettingsRow, SettingsSection, TargetScope } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { PasswordDialog } from '@/pages/settings/account/PasswordDialog'

export function PasswordSection() {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  return (
    <TargetScope prefix="settings.account">
      <SettingsSection>
        <SettingsRow label={m.auth_password()} target="password">
          <Button variant="secondary" size="sm" onClick={() => setOpen(true)}>{m.settings_changePassword()}</Button>
        </SettingsRow>
      </SettingsSection>
      <PasswordDialog open={open} onOpenChange={setOpen} supportsPlatformAccount={false} />
    </TargetScope>
  )
}
