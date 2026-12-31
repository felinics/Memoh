import { toast } from 'sonner'
import { isPlatformApiErrorReason, useCurrentUserQuery, useLogoutMutation } from '@/data'
import { useMessages } from '@/infra/i18n'

export function useExitDescription({ unsavedFiles, isLogout }: { unsavedFiles: boolean; isLogout: boolean }) {
  const m = useMessages()
  if (unsavedFiles) return m.chat_unsaved_files()
  return isLogout ? m.auth_logoutConfirm() : ''
}

export function useConfirmedLogout() {
  const user = useCurrentUserQuery({ enabled: false })
  const mutation = useLogoutMutation(user.data?.id ?? '')
  const m = useMessages()

  async function confirm(): Promise<boolean> {
    if (mutation.isPending) return false
    try {
      // Session cleanup can unmount the caller before per-call callbacks run.
      await mutation.mutateAsync()
      return true
    } catch (error) {
      toast.error(isPlatformApiErrorReason(error, 'ACCOUNT_CHANGED') ? m.auth_accountChangedTitle() : m.auth_logoutFailed())
      return false
    }
  }

  return { confirm, isPending: mutation.isPending }
}
