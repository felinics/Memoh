import { Button } from '@memohai/ui'
import { useMutation } from '@tanstack/react-query'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { notifyAuthSessionCleared, publishBrowserSessionChange } from '@/data'
import { accountClient } from '@/data/v2'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'
import { useFragmentCredential } from './useFragmentCredential'

export function EmailChangeCancelPage() {
  const m = useMessages()
  const router = useRouter()
  const token = useFragmentCredential('mc_ecc_')
  const status = useRouterState({ select: state => new URLSearchParams(state.location.searchStr).get('status') })
  const cancel = useMutation({
    mutationFn: () => accountClient.cancelEmailChange({ cancelToken: token }),
    retry: false,
    onSuccess: async () => {
      await notifyAuthSessionCleared('logout')
      publishBrowserSessionChange('logout')
      router.history.replace('/settings/email-change?status=canceled')
    },
    onError: error => toastApiError(error, m.auth_emailChangeInvalid()),
  })
  const canceled = cancel.isSuccess || status === 'canceled'
  const valid = !!token && status !== 'invalid' && !canceled
  return (
    <AuthFullscreenLayout title={m.auth_emailChangeCancelTitle()} subtitle={
      canceled ? m.auth_emailChangeCanceled() : valid ? m.auth_emailChangeCancelDesc() : m.auth_emailChangeInvalid()
    }>
      <div className="flex flex-col gap-3">
        {valid && (
          <Button variant="primary" loading={cancel.isPending} onClick={() => cancel.mutate()}>
            {m.auth_emailChangeCancelConfirm()}
          </Button>
        )}
        <Button variant="secondary" disabled={cancel.isPending} onClick={() => router.history.replace('/login')}>
          {m.auth_login()}
        </Button>
      </div>
    </AuthFullscreenLayout>
  )
}
