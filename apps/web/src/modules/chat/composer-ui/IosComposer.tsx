import { createInvocationId } from '@memohai/core/chat-engine'
import { useEffectEvent, useLayoutEffect, useRef, type RefObject } from 'react'
import { isNativeMobile } from '@/infra/native-mobile'
import { useTheme } from '@/shared/theme'
import { PASTED_TEXT_CHAR_THRESHOLD, PASTED_TEXT_LINE_THRESHOLD } from '../composer/useComposerAttachments'

type Action = 'pick' | 'openPanel' | 'choose' | 'selectModel' | 'effort' | 'remove' | 'preview'
  | 'slash' | 'confirmVoice' | 'cancelVoice' | 'stop' | 'send' | 'voice' | 'edit' | 'paste' | 'image'
type Command = 'focus' | 'blur' | 'dismiss' | 'submitted' | 'models' | 'tools' | 'preview'

interface ComposerEvent extends Event {
  session: string
  action: Action | 'height'
  revision: string
  value: string
}

interface Placement {
  x: number
  opacity: number
  interactive: boolean
}

interface ComposerPlugin {
  position(options: Placement & { session: string }): void
  sync(options: Placement & { session: string; revision: number; model: string; menus?: string; text?: string }): Promise<void>
  command(options: { session: string; name: Command; data?: string }): Promise<void>
}

export function getIosComposer() {
  if (!isNativeMobile()) return undefined
  const host = window as Window & { Capacitor?: { Plugins?: { MemohComposer?: ComposerPlugin } } }
  const plugin = host.Capacitor?.Plugins?.MemohComposer
  return typeof plugin?.position === 'function' ? plugin : undefined
}

export interface NativeEditor {
  value: string
  isConnected: boolean
  focus: () => void
  command: (name: Command, data?: string) => void
}

interface Props {
  plugin: ComposerPlugin
  editorRef: RefObject<NativeEditor | null>
  draft: string
  menus: string
  controls: {
    items: { id: string; label: string; icon?: string; image?: boolean }[]
    commands: { id: string; label: string; detail?: string }[]
    recording?: {
      time: string
      notice: string
      cancel: string
      confirm: string
      busy: boolean
      failed: boolean
      bars: readonly number[]
    }
    welcome: boolean
    placeholder: string
    inputDisabled: boolean
    primary: 'stop' | 'send' | 'voice'
    primaryLabel: string
    primaryDisabled: boolean
    busy: boolean
    showStop: boolean
    stopLabel: string
    addLabel: string
    toolsLabel?: string
    model?: string
    modelDisabled: boolean
  }
  onAction: (action: Action, value: string) => void
  onFailure: (error: unknown) => void
}

// Keyed by the shared draft slot. One native editor owns the cursor and marked
// text. Only committed edits cross the bridge, and only Web changes go back.
export function IosComposer({ plugin, editorRef, draft, controls, menus, onAction, onFailure }: Props) {
  const { isDark } = useTheme()
  const model = JSON.stringify({
    ...controls, dark: isDark, pasteChars: PASTED_TEXT_CHAR_THRESHOLD, pasteLines: PASTED_TEXT_LINE_THRESHOLD,
  })
  const slot = useRef<HTMLDivElement>(null)
  const refresh = useRef<() => void>(null)
  const failed = useEffectEvent(onFailure)
  const receive = useEffectEvent(onAction)
  const snapshot = useEffectEvent(() => ({ draft, model, menus }))

  useLayoutEffect(() => {
    if (!slot.current) return
    const element = slot.current
    const page = element.closest<HTMLElement>('[data-mobile-main-page]')
    let session = ''
    let revision = 0
    let lastModel = ''
    let lastMenus = ''
    let placement: Placement | undefined
    let frame = 0
    const field: NativeEditor = {
      value: snapshot().draft,
      isConnected: true,
      focus: () => command('focus'),
      command,
    }
    editorRef.current = field

    function onError(owner: string) {
      return (error: unknown) => {
        if (field.isConnected && session === owner) failed(error)
      }
    }

    function command(name: Command, data?: string) {
      if (placement) void plugin.command({ session, name, data }).catch(onError(session))
    }

    function sync() {
      const current = snapshot()
      const changed = field.value !== current.draft
      field.value = current.draft
      const nextMenus = current.menus !== lastMenus ? current.menus : undefined
      if (!placement || (!changed && !nextMenus && current.model === lastModel)) return
      const text = changed || !lastModel ? current.draft : undefined
      lastModel = current.model
      lastMenus = current.menus
      void plugin.sync({ session, model: lastModel, menus: nextMenus, revision, text, ...placement }).catch(onError(session))
    }
    refresh.current = sync

    function handle(event: Event) {
      const message = event as ComposerEvent
      if (!placement || message.session !== session) return
      if (message.action === 'height') {
        element.style.height = message.value + 'px'
        return
      }
      if (message.action === 'edit') {
        revision = Number(message.revision)
        field.value = message.value
      } else if (!placement.interactive) return
      receive(message.action, message.value)
    }

    function detach() {
      command('dismiss')
      session = ''
      element.dataset.iosComposer = ''
      placement = undefined
      lastModel = ''
      lastMenus = ''
      revision = 0
      cancelAnimationFrame(frame)
    }

    // The pager writes the destination inline before playing the spring.
    // Read its presented transform only while it moves. Keyboard layout is
    // entirely UIKit's responsibility and must not change editor ownership.
    function followPage() {
      if (!session) return
      cancelAnimationFrame(frame)
      const style = page && getComputedStyle(page)
      const x = style && style.transform !== 'none' ? new DOMMatrixReadOnly(style.transform).m41 : 0
      const opacity = covered ? 0 : Number(style?.opacity ?? 1)
      const interactive = !covered && !page?.inert && Math.abs(x) < 0.5
      const next = { x, opacity, interactive }
      if (!placement) {
        placement = next
        sync()
      } else if (x !== placement.x || opacity !== placement.opacity || interactive !== placement.interactive) {
        placement = next
        plugin.position({ session, ...next })
      }
      if (page?.getAnimations().some(a => a.playState === 'running')) frame = requestAnimationFrame(followPage)
    }

    let covered = false
    function updateLayers() {
      covered = Boolean(element.closest('[inert]:not([data-mobile-main-page]),[aria-hidden="true"],[hidden],[data-mobile-main-page="covered"]')
        || document.querySelector('.ui-dialog-popup:not([hidden]),[role="alertdialog"]:not([hidden])'))
      followPage()
    }

    function attach() {
      if (session) return
      session = createInvocationId()
      element.dataset.iosComposer = session
      updateLayers()
    }

    function blur(event: PointerEvent) {
      if (event.target instanceof Element && !event.target.closest('.chat-composer,.composer-menu')) command('blur')
    }

    window.addEventListener('memohComposer', handle)
    window.addEventListener('pagehide', detach)
    window.addEventListener('pageshow', attach)
    document.addEventListener('pointerdown', blur, true)
    const layers = new MutationObserver(updateLayers)
    for (let el: HTMLElement | null = element; el; el = el.parentElement) {
      layers.observe(el, { attributeFilter: ['inert', 'aria-hidden', 'hidden', 'data-mobile-main-page'], childList: el === document.body })
    }
    const motion = new MutationObserver(followPage)
    if (page) motion.observe(page, { attributeFilter: ['style'] })
    attach()
    return () => {
      field.isConnected = false
      editorRef.current = null
      refresh.current = null
      layers.disconnect()
      motion.disconnect()
      cancelAnimationFrame(frame)
      window.removeEventListener('memohComposer', handle)
      window.removeEventListener('pagehide', detach)
      window.removeEventListener('pageshow', attach)
      document.removeEventListener('pointerdown', blur, true)
      // A draft can acquire a server session ID on first send
      // in one React commit. Let its new owner claim the field before releasing it.
      queueMicrotask(detach)
    }
  }, [editorRef, plugin])

  useLayoutEffect(() => { refresh.current?.() }, [draft, model, menus])
  return <div ref={slot} data-ios-composer="" className="h-[84px] shrink-0" />
}
