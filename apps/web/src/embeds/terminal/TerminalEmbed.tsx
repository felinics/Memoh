import '@xterm/xterm/css/xterm.css'

import { useContext, useEffect, useEffectEvent, useRef, useState } from 'react'
import { FitAddon } from '@xterm/addon-fit'
import { WebLinksAddon } from '@xterm/addon-web-links'
import { Terminal } from '@xterm/xterm'
import { RefreshCw } from 'lucide-react'
import { Button, PushDrawerResizingContext, cn } from '@memohai/ui'
import {
  connectContainerTerminalWsUrl,
  currentWorkspaceSessionKey,
  registerSessionResetHook,
  registerTeamSwitchHook,
  resolveApiErrorMessage,
  useCurrentTeamId,
  useTerminalInfoQuery,
  useWorkspaceSessionKey,
  verifyWorkspaceActor,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages, useMessages } from '@/infra/i18n'
import {
  observeThemeTokens,
  readTerminalFontFamily,
  readXtermTheme,
} from './xterm-theme'

export type TerminalConnectionStatus =
  | 'loading'
  | 'connecting'
  | 'connected'
  | 'disconnected'
  | 'unavailable'
  | 'error'

export interface TerminalEmbedProps {
  botId: string
  teamId?: string
  tabId?: string
  className?: string
  autoFocus?: boolean
  onStatusChange?: (status: TerminalConnectionStatus) => void
  onOpenBrowserUrl?: (address: string) => void
  onTitleChange?: (title: string) => void
}

const MAX_SCROLLBACK_CHARS = 64 * 1024
const MAX_SCROLLBACK_ENTRIES = 16
const RESIZE_DEBOUNCE_MS = 100
const terminalScrollbackCache = new Map<string, string>()
registerSessionResetHook('terminal-scrollback', () => terminalScrollbackCache.clear())
registerTeamSwitchHook('terminal-scrollback', () => terminalScrollbackCache.clear())

function isContainerLocalUrl(rawUri: string): boolean {
  try {
    const parsed = new URL(rawUri)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return false
    }
    const hostname = parsed.hostname.toLowerCase()
    return hostname === 'localhost' || hostname === '127.0.0.1' || hostname === '0.0.0.0'
  } catch {
    return false
  }
}

function readScrollbackCache(key: string): string {
  const existing = terminalScrollbackCache.get(key)
  if (existing === undefined) return ''
  terminalScrollbackCache.delete(key)
  terminalScrollbackCache.set(key, existing)
  return existing
}

function appendScrollbackCache(key: string, chunk: string): void {
  if (!chunk) return
  const previous = terminalScrollbackCache.get(key) ?? ''
  let next = previous + chunk
  if (next.length > MAX_SCROLLBACK_CHARS) {
    next = next.slice(next.length - MAX_SCROLLBACK_CHARS)
    const firstNewline = next.indexOf('\n')
    if (firstNewline > 0 && firstNewline < 512) {
      next = next.slice(firstNewline + 1)
    }
  }
  terminalScrollbackCache.delete(key)
  terminalScrollbackCache.set(key, next)
  while (terminalScrollbackCache.size > MAX_SCROLLBACK_ENTRIES) {
    const oldestKey = terminalScrollbackCache.keys().next().value
    if (oldestKey === undefined) break
    terminalScrollbackCache.delete(oldestKey)
  }
}

export function TerminalEmbed({
  botId,
  teamId,
  tabId,
  className,
  autoFocus = true,
  onStatusChange,
  onOpenBrowserUrl,
  onTitleChange,
}: TerminalEmbedProps) {
  const m = useMessages()
  const containerRef = useRef<HTMLDivElement | null>(null)
  const fitRef = useRef<(() => void) | null>(null)
  const resizing = useContext(PushDrawerResizingContext)
  const isResizing = useEffectEvent(() => resizing)
  const onStatusChangeRef = useRef(onStatusChange)
  const onOpenBrowserUrlRef = useRef(onOpenBrowserUrl)
  const onTitleChangeRef = useRef(onTitleChange)
  const [reconnectNonce, setReconnectNonce] = useState(0)
  const [socketStatus, setSocketStatus] = useState<TerminalConnectionStatus>('connecting')
  const [statusMessage, setStatusMessage] = useState('')
  const scope = useWorkspaceSessionKey()
  const { teamId: currentTeam } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? currentTeam
  const cacheKey = JSON.stringify([scope, resolvedTeamId, botId, tabId])
  const autoFocusRef = useRef(autoFocus)
  useEffect(() => {
    autoFocusRef.current = autoFocus
  }, [autoFocus])

  const terminalInfoQuery = useTerminalInfoQuery(botId, { teamId })
  const isAvailable =
    Boolean(scope) && resolvedTeamId === currentTeam
    && !terminalInfoQuery.isPending
    && !terminalInfoQuery.isError
    && terminalInfoQuery.data?.available === true

  const effectiveStatus: TerminalConnectionStatus = !scope || resolvedTeamId !== currentTeam || terminalInfoQuery.isPending
    ? 'loading'
    : terminalInfoQuery.isError
      ? 'error'
      : terminalInfoQuery.data?.available !== true
        ? 'unavailable'
        : socketStatus

  useEffect(() => {
    onStatusChangeRef.current = onStatusChange
  }, [onStatusChange])

  useEffect(() => {
    onOpenBrowserUrlRef.current = onOpenBrowserUrl
  }, [onOpenBrowserUrl])

  useEffect(() => {
    onTitleChangeRef.current = onTitleChange
  }, [onTitleChange])

  useEffect(() => {
    onStatusChangeRef.current?.(effectiveStatus)
  }, [effectiveStatus])

  // Changing the grid on every drag step can leave partial shell prompts behind.
  useEffect(() => {
    if (!resizing) fitRef.current?.()
  }, [resizing])

  useEffect(() => {
    if (!isAvailable) return
    const container = containerRef.current
    if (!container) return

    let disposed = false
    let socket: WebSocket | null = null
    let lastCols = 0
    let lastRows = 0

    const controller = new AbortController()
    const encoder = new TextEncoder()
    const decoder = new TextDecoder()
    const term = new Terminal({
      cursorBlink: true,
      fontSize: 13,
      lineHeight: 1.35,
      scrollback: 5000,
      fontFamily: readTerminalFontFamily(),
      theme: readXtermTheme(),
    })
    const fitAddon = new FitAddon()
    const webLinksAddon = new WebLinksAddon((_event, uri) => {
      if (isContainerLocalUrl(uri) && onOpenBrowserUrlRef.current) {
        onOpenBrowserUrlRef.current(uri)
        return
      }
      void getBrowserHost().openExternal(uri)
    })

    term.loadAddon(fitAddon)
    term.loadAddon(webLinksAddon)
    term.open(container)

    const sendResize = () => {
      if (!socket || socket.readyState !== WebSocket.OPEN) return
      const cols = term.cols
      const rows = term.rows
      if (cols <= 0 || rows <= 0) return
      if (cols === lastCols && rows === lastRows) return
      lastCols = cols
      lastRows = rows
      socket.send(JSON.stringify({ type: 'resize', cols, rows }))
    }

    const safeFit = () => {
      if (disposed || isResizing()) return
      if (container.clientWidth <= 0 || container.clientHeight <= 0) return
      try {
        fitAddon.fit()
        sendResize()
      } catch {
        // Ignore transient fit errors while container is hidden or collapsing.
      }
    }

    fitRef.current = safeFit
    safeFit()

    const cachedScrollback = readScrollbackCache(cacheKey)
    if (cachedScrollback) {
      term.write(
        cachedScrollback.endsWith('\n')
          ? `${cachedScrollback}\x1b[0m`
          : `${cachedScrollback}\x1b[0m\r\n`,
      )
    }

    const titleDisposable = term.onTitleChange((title) => {
      onTitleChangeRef.current?.(title.trim())
    })

    const dataDisposable = term.onData((data) => {
      if (!socket || socket.readyState !== WebSocket.OPEN) return
      socket.send(encoder.encode(data))
    })

    const binaryDisposable = term.onBinary((data) => {
      if (!socket || socket.readyState !== WebSocket.OPEN) return
      const bytes = new Uint8Array(data.length)
      for (let i = 0; i < data.length; i += 1) {
        bytes[i] = data.charCodeAt(i) & 0xff
      }
      socket.send(bytes)
    })

    let resizeTimer: ReturnType<typeof setTimeout>
    const resizeObserver = new ResizeObserver(() => {
      clearTimeout(resizeTimer)
      if (!isResizing()) resizeTimer = setTimeout(safeFit, RESIZE_DEBOUNCE_MS)
    })
    resizeObserver.observe(container)

    const stopThemeObserver = observeThemeTokens(() => {
      if (disposed) return
      term.options.theme = readXtermTheme()
      term.options.fontFamily = readTerminalFontFamily()
    })

    const connect = async () => {
      setSocketStatus('connecting')
      setStatusMessage('')
      try {
        await verifyWorkspaceActor(scope, resolvedTeamId, controller.signal)
        if (disposed) return
        const wsUrl = await connectContainerTerminalWsUrl(botId, {
          cols: term.cols > 0 ? term.cols : 80,
          rows: term.rows > 0 ? term.rows : 24,
          teamId: resolvedTeamId,
        })
        if (disposed || currentWorkspaceSessionKey() !== scope) return

        const ws = new WebSocket(wsUrl)
        ws.binaryType = 'arraybuffer'
        socket = ws

        ws.addEventListener('open', () => {
          if (disposed || socket !== ws) return
          lastCols = 0
          lastRows = 0
          setSocketStatus('connected')
          setStatusMessage('')
          safeFit()
          if (autoFocusRef.current) {
            term.focus()
          }
        })

        ws.addEventListener('message', (event) => {
          if (disposed || socket !== ws) return
          if (event.data instanceof ArrayBuffer) {
            const bytes = new Uint8Array(event.data)
            term.write(bytes)
            appendScrollbackCache(cacheKey, decoder.decode(bytes, { stream: true }))
          } else if (event.data instanceof Blob) {
            void event.data.arrayBuffer().then((buffer) => {
              if (!disposed && socket === ws) {
                const bytes = new Uint8Array(buffer)
                term.write(bytes)
                appendScrollbackCache(cacheKey, decoder.decode(bytes, { stream: true }))
              }
            })
          } else if (typeof event.data === 'string') {
            term.write(event.data)
            appendScrollbackCache(cacheKey, event.data)
          }
        })

        ws.addEventListener('error', () => {
          if (disposed || socket !== ws) return
          setSocketStatus('error')
          setStatusMessage(getMessages().v15_terminal_connectionFailed())
        })

        ws.addEventListener('close', (event) => {
          if (disposed || socket !== ws) return
          setSocketStatus('disconnected')
          setStatusMessage(event.reason || getMessages().v15_terminal_disconnected())
        })
      } catch (error) {
        if (disposed) return
        setSocketStatus('error')
        setStatusMessage(resolveApiErrorMessage(error, getMessages().v15_terminal_connectFailed()))
      }
    }

    void connect()

    return () => {
      disposed = true
      controller.abort()
      const trailingText = decoder.decode()
      if (trailingText) {
        appendScrollbackCache(cacheKey, trailingText)
      }
      fitRef.current = null
      clearTimeout(resizeTimer)
      resizeObserver.disconnect()
      stopThemeObserver()
      titleDisposable.dispose()
      dataDisposable.dispose()
      binaryDisposable.dispose()
      if (socket) {
        try {
          socket.close()
        } catch {
          // Ignore close error on teardown.
        }
        socket = null
      }
      term.dispose()
    }
  }, [botId, cacheKey, isAvailable, reconnectNonce, resolvedTeamId, scope])

  const handleReconnect = () => {
    if (terminalInfoQuery.isError || terminalInfoQuery.data?.available !== true) {
      void terminalInfoQuery.refetch()
      return
    }
    setReconnectNonce((value) => value + 1)
  }

  const showStatusBanner =
    effectiveStatus === 'disconnected'
    || effectiveStatus === 'error'
    || effectiveStatus === 'unavailable'

  const bannerMessage = terminalInfoQuery.isError
    ? resolveApiErrorMessage(terminalInfoQuery.error, m.v15_terminal_checkStatusFailed())
    : terminalInfoQuery.data?.available !== true
      ? m.v15_terminal_unavailable()
      : statusMessage || m.v15_terminal_disconnected()

  return (
    <div
      className={cn(
        'group/terminal relative flex h-full w-full flex-col overflow-hidden bg-page text-ink',
        className,
      )}
    >
      {isAvailable ? (
        <div
          ref={containerRef}
          className="h-full w-full min-h-0 flex-1 overflow-hidden px-2 py-1.5"
        />
      ) : (
        <div className="flex h-full w-full flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
          <p className="text-sm text-ink-2">
            {effectiveStatus === 'loading' ? m.v15_terminal_checking() : bannerMessage}
          </p>
          {effectiveStatus !== 'loading' ? (
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<RefreshCw className="size-3.5" />}
              onClick={handleReconnect}
            >
              {m.v15_terminal_reconnect()}
            </Button>
          ) : null}
        </div>
      )}

      {isAvailable && showStatusBanner ? (
        <div className="flex items-center justify-between gap-3 border-t border-line bg-rail px-3 py-1.5 text-xs text-ink-2">
          <span className="truncate">{bannerMessage}</span>
          <Button
            size="xs"
            variant="secondary"
            leadingIcon={<RefreshCw className="size-3" />}
            onClick={handleReconnect}
          >
            {m.v15_terminal_reconnect()}
          </Button>
        </div>
      ) : null}
    </div>
  )
}

export default TerminalEmbed
