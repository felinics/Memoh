import { useEffect, useEffectEvent, useLayoutEffect, useState } from 'react'
import { fontFamilyNames, useUserPreferences } from '@/data'
import { useMessages } from '@/infra/i18n'
import { getNativeSettingsPlugin, type SettingsPlugin } from '@/infra/native-mobile'
import { useTargetOrchestrator } from '@/shared/targets'
import { useTheme } from '@/shared/theme'

export type NativePage = 'index' | 'appearance' | 'advanced' | 'panel'
interface SettingsAction extends Event {
  session: string
  page: string
  action: string
  value: string
}

// A bridge failure can affect this visit only. A subsequent open retries the
// native presenter without persisting a platform preference in Web storage.
export function useNativeSettings(open: boolean) {
  const [failed, setFailed] = useState(false)
  if (!open && failed) setFailed(false)
  return {
    plugin: failed ? undefined : getNativeSettingsPlugin(),
    fallback(error: unknown) {
      console.error('Could not display native settings', error)
      setFailed(true)
    },
  }
}

export interface Presentation {
  plugin: SettingsPlugin
  session: string
  onBack: () => void
  fallback: (error: unknown) => void
}

// One native window spans the settings routes. Each route publishes only its own
// view data and accepts events only from the matching presentation.
export function useSettingsPage<T extends { type: NativePage; name?: string }>(
  { plugin, session, onBack, fallback }: Presentation,
  title: string,
  body: T,
  onAction: (action: string, value: string) => void,
) {
  const m = useMessages()
  const { isDark, preference } = useTheme()
  const { uiFontFamily } = useUserPreferences()
  const targets = useTargetOrchestrator()
  const target = targets?.activeTarget
  const model = JSON.stringify({
    title, body, isDark, preference, target,
    uiFonts: fontFamilyNames(uiFontFamily),
    back: m.common_back(), empty: m.common_noData(),
    clear: m.common_clear(),
  })
  const receive = useEffectEvent((event: SettingsAction) => {
    if (event.session !== session || event.page !== (body.name ?? body.type)) return
    if (event.action === 'back') onBack()
    else if (event.action === 'presented') targets?.notifyTargetPresented(event.value)
    else onAction(event.action, event.value)
  })
  const onError = useEffectEvent(fallback)

  useLayoutEffect(() => {
    const handle = (event: Event) => receive(event as SettingsAction)
    window.addEventListener('memohSettingsAction', handle)
    return () => window.removeEventListener('memohSettingsAction', handle)
  }, [])

  useLayoutEffect(() => {
    let current = true
    void plugin.present({ session, model }).catch((error: unknown) => {
      if (current) onError(error)
    })
    return () => { current = false }
  }, [plugin, session, model])
}

export function useSettingsWindow(plugin: SettingsPlugin, session: string, visible: boolean, onEntered: () => void) {
  const entered = useEffectEvent(onEntered)
  useEffect(() => {
    if (!visible) return
    function handle(event: Event) {
      const action = event as SettingsAction
      if (action.session === session && action.action === 'entered') entered()
    }
    function dismiss() {
      void plugin.dismiss({ session }).catch(error => console.error('Could not dismiss Android settings', error))
    }
    window.addEventListener('memohSettingsAction', handle)
    window.addEventListener('pagehide', dismiss)
    return () => {
      window.removeEventListener('memohSettingsAction', handle)
      window.removeEventListener('pagehide', dismiss)
      dismiss()
    }
  }, [plugin, session, visible])
}
