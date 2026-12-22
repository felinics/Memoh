import { parseSafeHttpUrl } from '@memohai/core/host'
import {
  isApiErrorCode,
  requestConnectorReauth,
  resolveApiErrorMessage,
} from '@/data'
import {
  getBrowserHost,
  navigatePopupWindow,
  openPopupWindow,
} from '@/infra/browser-host'
import { getMessages } from '@/infra/i18n'

export function canOpenDesktopExternalUrl(): boolean {
  return getBrowserHost().kind === 'desktop'
}

// Older catalogs omit status. A negative status may be cached after an
// operator fixes the configuration, so only gate automatic authorization.
export function canAutoStartConnectorOAuth(status?: string): boolean {
  return status === undefined || status === 'ready'
}

export function prepareConnectorOAuthPopup(loadingMessage?: string): Window | null {
  if (canOpenDesktopExternalUrl()) return null
  return openPopupWindow({
    // Separate authorizations must not navigate or close each other's window.
    name: '_blank',
    width: 600,
    height: 700,
    loadingTitle: 'Connect-It',
    loadingMessage: loadingMessage ?? getMessages().common_loading(),
  })
}

export async function openConnectorOAuthURL(url: string, popup: Window | null): Promise<void> {
  let safeUrl: string
  try {
    safeUrl = parseSafeHttpUrl(url)
  } catch {
    popup?.close()
    throw new Error('oauth_failed')
  }

  const host = getBrowserHost()
  if (host.kind === 'desktop') {
    await host.openExternal(safeUrl)
    return
  }

  if (!navigatePopupWindow(popup, safeUrl)) {
    throw new Error('oauth_popup_blocked')
  }
}

export function connectorOAuthErrorMessage(error: unknown): string | null {
  if (!(error instanceof Error)) return null
  const m = getMessages()
  if (error.message === 'oauth_popup_blocked') return m.connectors_oauthPopupBlocked()
  if (error.message === 'oauth_failed') return m.connectors_oauthFailed()
  return null
}

export function connectorErrorMessage(
  error: unknown,
  context: {
    readonly role?: string
    readonly connector: string
    readonly fallback: string
  },
): string {
  const oauthMessage = connectorOAuthErrorMessage(error)
  if (oauthMessage) return oauthMessage

  if (isApiErrorCode(error, 'connector.oauth_client_not_configured')) {
    const m = getMessages()
    return context.role === 'admin'
      ? m.connectors_oauthAppNotConfigured_admin({ connector: context.connector })
      : m.connectors_oauthAppNotConfigured_member({ connector: context.connector })
  }

  return resolveApiErrorMessage(error, context.fallback)
}

export async function reauthorizeConnector(
  botId: string,
  connectionId: string,
  popup: Window | null,
  options: {
    readonly signal: AbortSignal
    readonly teamId: string
    readonly scope: string
    readonly connectorType?: string
  },
): Promise<void> {
  if (!popup && !canOpenDesktopExternalUrl()) throw new Error('oauth_popup_blocked')
  await requestConnectorReauth(botId, connectionId, {
    ...options,
    window: {
      open: url => openConnectorOAuthURL(url, popup),
      closed: popup ? () => popup.closed : undefined,
      close: popup ? () => popup.close() : undefined,
    },
  })
}

export function reauthorizeFailureNotice(
  error: unknown,
  context: {
    readonly role?: string
    readonly connectorType?: string
    readonly catalogName?: string
  },
): { readonly message: string; readonly duration?: number } {
  const connectorName = context.catalogName || context.connectorType || ''
  const message = connectorErrorMessage(error, {
    role: context.role,
    connector: connectorName,
    fallback: getMessages().connectors_oauthFailed(),
  })
  const persistent = isApiErrorCode(error, 'connector.oauth_client_not_configured')
  return {
    message,
    duration: persistent ? Number.POSITIVE_INFINITY : undefined,
  }
}
