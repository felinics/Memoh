import { toast } from 'sonner'
import { supportActions, useCurrentUserQuery, useSupportState, useLogoutMutation } from '@/data'
import { useMessages } from '@/infra/i18n'

export function useExitDescription({ unsavedFiles, isLogout }: { unsavedFiles: boolean; isLogout: boolean }) {
  const m = useMessages()
  const feedbackDraft = useSupportState((state) => state.hasDraft)
  const warning = [
    feedbackDraft && (supportActions().discardDraftLabel?.(m) ?? m.chat_unsaved_description()),
    unsavedFiles && m.chat_unsaved_files(),
  ].filter(Boolean).join(' ')
  return warning || (isLogout ? m.auth_logoutConfirm() : '')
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
      toast.error(supportActions().logoutError?.(error, m) ?? m.auth_logoutFailed())
      return false
    }
  }

  return { confirm, isPending: mutation.isPending }
}
