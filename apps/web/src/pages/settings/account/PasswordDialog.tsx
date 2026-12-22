import { activeEdition } from '@/editions'
import { useState } from 'react'
import { toast } from 'sonner'
import { useUpdateDataPlanePasswordMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { form } from '@/shared/settings/form'
import { SettingsForm } from '@/shared/settings/SettingsForm'

export interface PasswordDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly supportsPlatformAccount: boolean
}

export function PasswordDialog({
  open,
  onOpenChange,
  supportsPlatformAccount,
}: PasswordDialogProps) {
  const m = useMessages()
  const changePassword = activeEdition.usePasswordUpdate()
  const ossUpdatePasswordMutation = useUpdateDataPlanePasswordMutation()

  const [currentPassword, setCurrentPassword] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')

  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (!open) {
      setCurrentPassword('')
      setNewPassword('')
      setConfirmPassword('')
    }
  }

  const hasInput =
    currentPassword.length > 0 && newPassword.length > 0 && confirmPassword.length > 0
  const isMismatch =
    newPassword.length > 0 && confirmPassword.length > 0 && newPassword !== confirmPassword

  async function handleSubmit() {
    const credentials = { current_password: currentPassword, new_password: newPassword }
    try {
      if (supportsPlatformAccount && changePassword) {
        await changePassword(credentials)
      } else {
        await ossUpdatePasswordMutation.mutateAsync({ body: credentials })
      }
      toast.success(m.settings_passwordUpdated())
      onOpenChange(false)
    } catch (error) {
      toastApiError(error, m.settings_passwordUpdateFailed())
    }
  }

  return (
    <SettingsForm
      name="account/password"
      title={m.settings_changePassword()}
      open={open}
      onOpenChange={onOpenChange}
      sections={[
        form.section(
          form.field('current', m.settings_currentPassword(), currentPassword, setCurrentPassword, {
            format: 'password', hint: m.settings_currentPassword(),
          }),
          form.field('new', m.settings_newPassword(), newPassword, setNewPassword, {
            format: 'password', hint: m.settings_newPassword(),
          }),
          form.field('confirmation', m.settings_confirmPassword(), confirmPassword, setConfirmPassword, {
            format: 'password', hint: m.settings_confirmPassword(),
            error: isMismatch ? m.settings_passwordNotMatch() : undefined,
          }),
        ),
      ]}
      submit={{
        id: 'update', label: m.settings_updatePassword(), run: handleSubmit, disabled: !hasInput || isMismatch,
      }}
      web={{
        showClose: false,
        field: id => ({
          id: id === 'confirmation' ? 'pw-confirm' : `pw-${id}`,
          invalid: id === 'new' && isMismatch,
          autoComplete: id === 'current' ? 'current-password' : 'new-password',
        }),
      }}
    />
  )
}
