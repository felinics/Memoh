import { useRouter, useRouterState, type RouterHistory } from '@tanstack/react-router'
import { useState } from 'react'
import { getActiveBackHistoryTracker } from '@/infra/back-history'
import { parseSettingsHash } from './settings-hash'

export interface WorkspacePreview {
  readonly botId: string
  readonly sessionId: string | null
}

type ToolSection = 'computer' | 'folder' | 'agent' | 'mode'
type ChatPicker = 'attachments' | 'chat-switcher' | 'models' | 'tools' | ToolSection
type MobileLayer =
  | { readonly kind: 'workspace'; readonly scope: string; readonly preview?: WorkspacePreview }
  | { readonly kind: ChatPicker }

declare module '@tanstack/react-router' {
  interface HistoryState {
    mobileLayer?: MobileLayer
  }
}

// A direct link has no previous in-app entry to intercept. Only opening a
// surface adds a step. Going from a picker to its destination consumes it.
export function openMobileLayer(history: RouterHistory, layer: MobileLayer, href = history.location.href) {
  const { state } = history.location
  const next = { ...state, chatOrigin: state.chatOrigin ?? state.__TSR_key, mobileLayer: layer }
  if (state.mobileLayer) history.replace(href, next)
  else history.push(href, next)
}

// Expanding a section changes the contents of the tools popup, not its
// depth. One Back closes the popup even after several sections were opened.
function isToolSection(kind?: MobileLayer['kind']): kind is ToolSection {
  return kind === 'computer' || kind === 'folder' || kind === 'agent' || kind === 'mode'
}

function isOpen(kind: ChatPicker, layer?: MobileLayer) {
  return layer?.kind === kind || (kind === 'tools' && isToolSection(layer?.kind))
}

export function canGoBackInApp(history: Pick<RouterHistory, 'canGoBack'>): boolean {
  const tracker = getActiveBackHistoryTracker()
  return tracker ? tracker.canGoBack() : history.canGoBack()
}

export function closeMobileLayer(history: RouterHistory): void {
  const { href, state } = history.location
  if (!state.mobileLayer) return
  if (canGoBackInApp(history)) {
    history.back()
    return
  }
  const next = { ...state }
  delete next.mobileLayer
  history.replace(href, next)
}

export function useChatPicker(kind: ChatPicker, isMobile: boolean) {
  const { history } = useRouter()
  const selected = useRouterState({ select: ({ location }) => isOpen(kind, location.state.mobileLayer) })
  const settingsOpen = useRouterState({ select: ({ location }) => Boolean(parseSettingsHash(location.hash)) })
  const [desktopOpen, setDesktopOpen] = useState(false)

  if ((isMobile || settingsOpen) && desktopOpen) {
    setDesktopOpen(false)
  }

  const open = settingsOpen ? false : (isMobile ? selected : desktopOpen)

  function setOpen(next: boolean) {
    if (!isMobile) {
      setDesktopOpen(settingsOpen ? false : next)
      return
    }
    if (next === open) return
    if (next) {
      if (settingsOpen) return
      openMobileLayer(history, { kind })
    } else if (isOpen(kind, history.location.state.mobileLayer)) {
      if (isToolSection(kind)) openMobileLayer(history, { kind: 'tools' })
      else closeMobileLayer(history)
    }
  }

  return [open, setOpen] as const
}
