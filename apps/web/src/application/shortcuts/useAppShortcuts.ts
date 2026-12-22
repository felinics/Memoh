import { useEffect, useLayoutEffect, useRef } from 'react'
import {
  appKeyboardCommands,
  createKeyboardCommandRegistry,
  detectPlatform,
  handleKeyboardShortcut,
  selectWebBindings,
  type AppKeyboardCommand,
  type KeyboardBinding,
  type KeyboardPlatform,
} from '@memohai/core/commands'
import {
  canDispatchKeyboardCommand,
  focusIsInTextInput,
  getSharedKeyboardShortcutsController,
  isAltGraphEvent,
  isImeComposingEvent,
  selectActiveKeyboardBindings,
  type KeyboardShortcutsController,
} from '@/infra/keyboard-context'

export type AppShortcutHandler = () => boolean | void

export interface AppShortcutHandlers {
  readonly toggleSidebar?: AppShortcutHandler
  readonly openSearch?: AppShortcutHandler
  readonly openSettings?: AppShortcutHandler
  readonly newChatSession?: AppShortcutHandler
  readonly focusChatInput?: AppShortcutHandler
  readonly saveActiveFile?: AppShortcutHandler
  readonly closeCurrentWorkspaceTab?: AppShortcutHandler
  readonly nextWorkspaceTab?: AppShortcutHandler
  readonly previousWorkspaceTab?: AppShortcutHandler
  readonly showSessions?: AppShortcutHandler
  readonly showSchedule?: AppShortcutHandler
  readonly showSupermarket?: AppShortcutHandler
  readonly newTerminal?: AppShortcutHandler
  readonly newBrowser?: AppShortcutHandler
  readonly showFiles?: AppShortcutHandler
  readonly closeOverlay?: AppShortcutHandler
}

export interface UseAppShortcutsOptions {
  readonly pathname: string
  readonly hash?: string
  readonly getHash?: () => string
  readonly enabled?: boolean
  readonly handlers: AppShortcutHandlers
  readonly controller?: KeyboardShortcutsController
}

const TERMINAL_OR_VNC_OWNER = '.xterm, canvas[data-novnc], [data-vnc-canvas]'

export function getAppShortcutsController(): KeyboardShortcutsController {
  return getSharedKeyboardShortcutsController()
}

function focusIsInTerminalOrVnc(root: Document = document): boolean {
  const active = root.activeElement
  if (!active || typeof (active as Element).closest !== 'function') return false
  return Boolean(active.closest(TERMINAL_OR_VNC_OWNER))
}

function matchesPlatformMod(event: KeyboardEvent, platform: KeyboardPlatform): boolean {
  return platform === 'mac'
    ? event.metaKey && !event.ctrlKey
    : event.ctrlKey && !event.metaKey
}

function isOpenSearchEvent(event: KeyboardEvent, platform: KeyboardPlatform): boolean {
  if (!matchesPlatformMod(event, platform) || event.altKey || event.shiftKey) return false
  return event.key.toLowerCase() === 'k' || event.code === 'KeyK'
}

function isCloseOverlayEvent(event: KeyboardEvent): boolean {
  return event.key === 'Escape' && !event.metaKey && !event.ctrlKey && !event.altKey && !event.shiftKey
}

function resolveEffectiveWebBindings(
  controller: KeyboardShortcutsController,
  root: Document,
): KeyboardBinding[] {
  const bindings = controller.getEffectiveBindings()
  const webBindings = selectActiveKeyboardBindings(selectWebBindings(bindings), root)

  if (focusIsInTerminalOrVnc(root)) {
    return webBindings.filter((binding) => binding.escapesTerminal === true)
  }

  if (focusIsInTextInput(root)) {
    return webBindings.filter((binding) => Boolean(binding.mod || binding.alt))
  }

  return webBindings
}

export function useAppShortcuts(options: UseAppShortcutsOptions): void {
  const { pathname, hash, getHash, enabled = true, handlers, controller } = options
  const handlersRef = useRef(handlers)
  const pathnameRef = useRef(pathname)
  const hashRef = useRef(hash)
  const getHashRef = useRef(getHash)

  useLayoutEffect(() => {
    handlersRef.current = handlers
    pathnameRef.current = pathname
    hashRef.current = hash
    getHashRef.current = getHash
  })

  useEffect(() => {
    if (!enabled || typeof window === 'undefined' || typeof document === 'undefined') return

    const activeController = controller ?? getAppShortcutsController()
    const platform = activeController.platform ?? detectPlatform()
    const resolveRoute = () => ({
      path: pathnameRef.current,
      hash: getHashRef.current?.() ?? hashRef.current ?? window.location.hash,
    })

    const registry = createKeyboardCommandRegistry((command) =>
      canDispatchKeyboardCommand(command, resolveRoute(), document),
    )

    const registerCommand = (
      command: AppKeyboardCommand,
      pick: (h: AppShortcutHandlers) => AppShortcutHandler | undefined,
    ) => {
      registry.register(command, () => {
        const handler = pick(handlersRef.current)
        if (!handler) return false
        return handler() !== false
      })
    }

    registerCommand(appKeyboardCommands.toggleSidebar, (h) => h.toggleSidebar)
    registerCommand(appKeyboardCommands.openSettings, (h) => h.openSettings)
    registerCommand(appKeyboardCommands.newChatSession, (h) => h.newChatSession)
    registerCommand(appKeyboardCommands.focusChatInput, (h) => h.focusChatInput)
    registerCommand(appKeyboardCommands.saveActiveFile, (h) => h.saveActiveFile)
    registerCommand(appKeyboardCommands.closeCurrentWorkspaceTab, (h) => h.closeCurrentWorkspaceTab)
    registerCommand(appKeyboardCommands.nextWorkspaceTab, (h) => h.nextWorkspaceTab)
    registerCommand(appKeyboardCommands.previousWorkspaceTab, (h) => h.previousWorkspaceTab)
    registerCommand(appKeyboardCommands.showSessions, (h) => h.showSessions)
    registerCommand(appKeyboardCommands.showSchedule, (h) => h.showSchedule)
    registerCommand(appKeyboardCommands.showSupermarket, (h) => h.showSupermarket)
    registerCommand(appKeyboardCommands.newTerminal, (h) => h.newTerminal)
    registerCommand(appKeyboardCommands.newBrowser, (h) => h.newBrowser)
    registerCommand(appKeyboardCommands.showFiles, (h) => h.showFiles)

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || isImeComposingEvent(event)) return
      if (isAltGraphEvent(event) && !(platform === 'mac' && event.metaKey)) return

      const currentHandlers = handlersRef.current
      if (isCloseOverlayEvent(event)) {
        if (event.repeat || !currentHandlers.closeOverlay) return
        if (currentHandlers.closeOverlay() === true) {
          event.preventDefault()
        }
        return
      }

      // Search has a Web-only default. A saved 1.0 shortcut can use the
      // same chord. Let the active command claim it in its own context first.
      const eligibleBindings = resolveEffectiveWebBindings(activeController, document)
      if (handleKeyboardShortcut(event, registry, eligibleBindings, platform)) return

      if (currentHandlers.openSearch && isOpenSearchEvent(event, platform)) {
        if (focusIsInTerminalOrVnc(document)) return
        if (!canDispatchKeyboardCommand(appKeyboardCommands.toggleSidebar, resolveRoute(), document)) return
        if (event.repeat) {
          event.preventDefault()
          return
        }
        if (currentHandlers.openSearch() !== false) {
          event.preventDefault()
        }
      }
    }

    window.addEventListener('keydown', onKeyDown)
    return () => {
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [controller, enabled])
}
