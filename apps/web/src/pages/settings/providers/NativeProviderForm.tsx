import { useDeviceCodeCountdown } from '@memohai/ui'
import { toast } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { getBrowserHost } from '@/infra/browser-host'
import { copySensitiveText } from '@/infra/native-mobile'
import { settings, type NativePanelProps } from '@/shared/settings/native-panel'
import { ModelListSection, type ModelListSectionProps } from './ModelListSection'
import type { ProviderFormState } from './useModelProviderEditor'

function useAuthorization(auth: ProviderFormState['authorization']) {
  const m = useMessages()
  const device = auth?.device
  const { expired, remainingLabel } = useDeviceCodeCountdown(device?.expires_at)
  if (!auth) return null
  if (auth.step === 'loading') return settings.group(auth.title, settings.info(m.common_loading()))
  const code = device?.user_code?.trim()
  const url = device?.verification_uri?.trim()
  function verify() {
    if (!code || !url || expired) return
    void copySensitiveText(code).then(copied => { if (!copied) toast.error(m.deviceCode_copyFailed()) })
    void getBrowserHost().openExternal(url)
  }

  return settings.group(auth.title,
    settings.info(auth.accountLabel, auth.description),
    auth.action,
    device && settings.info(auth.hint, url),
    device && settings.info(expired ? m.deviceCode_codeExpired() : code ?? '',
      !expired && remainingLabel ? m.deviceCode_expiresIn({ time: remainingLabel }) : undefined),
    device && (expired ? auth.renew : settings.action('verify', m.deviceCode_copyAndOpen(), verify, { tone: 'primary' })))
}

export function NativeProviderForm({ page, models, state }: {
  page: NativePanelProps
  models: ModelListSectionProps
  state: ProviderFormState
}) {
  const config = state.configuration
  const authorization = useAuthorization(state.authorization)
  return (
    <ModelListSection
      {...models}
      nativePage={{
        ...page,
        loading: state.loading,
        groups: [
          ...page.groups,
          config && settings.group(config.title, ...config.fields, config.test, config.save),
          authorization,
        ],
      }}
    />
  )
}
