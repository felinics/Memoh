import { useEffect, useId, useRef, useState, type FormEvent } from 'react'
import { Globe, RefreshCw, SquareArrowOutUpRight } from 'lucide-react'
import { Button, IconButton, Input, cn } from '@memohai/ui'
import {
  apiErrorStatus,
  browserSessionLaunchUrl,
  resolveApiErrorMessage,
  useCreateContainerBrowserSessionMutation,
  useDeleteContainerBrowserSessionMutation,
  useKeepaliveContainerBrowserSessionMutation,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages, useMessages } from '@/infra/i18n'
import {
  attachNativePreviewSurface,
  openNativePreview,
  resolvePreviewLaunchUrl,
  type NativePreviewSurfaceController,
} from './native-preview-coordinator'

const KEEPALIVE_INTERVAL_MS = 30_000

export interface BrowserPreviewEmbedProps {
  botId: string
  teamId?: string
  initialPort?: number
  initialPath?: string
  initialAddress?: string
  isActive?: boolean
  className?: string
}

interface ParsedPortTarget {
  port: number
  path: string
}

interface BrowserSessionResponse {
  id?: string
  url?: string
  expires_at?: string
}

interface BrowserSessionState {
  readonly requestKey: string
  readonly sessionId: string
  readonly launchUrl: string
  readonly error: string
}

interface InputErrorState {
  readonly scopeKey: string
  readonly message: string
}

function normalizePath(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed || trimmed === '/') return '/'
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`
}

function formatAddress(port: number, path: string): string {
  const normalizedPath = normalizePath(path)
  return normalizedPath === '/'
    ? `http://localhost:${port}`
    : `http://localhost:${port}${normalizedPath}`
}

export function parseContainerAddress(raw: string): ParsedPortTarget | null {
  const trimmed = raw.trim()
  if (!trimmed) return null

  // Plain port number or port + path (e.g. "3000" or "3000/app?x=1")
  const portOnlyMatch = trimmed.match(/^(\d{1,5})(\/.*)?$/)
  if (portOnlyMatch) {
    const port = Number(portOnlyMatch[1])
    if (Number.isInteger(port) && port >= 1 && port <= 65535) {
      return {
        port,
        path: normalizePath(portOnlyMatch[2] ?? '/'),
      }
    }
    return null
  }

  // Full or scheme-less URL (e.g. "http://localhost:3000/path" or "127.0.0.1:8080/api")
  const candidate = /^[a-zA-Z][a-zA-Z\d+.-]*:\/\//.test(trimmed)
    ? trimmed
    : `http://${trimmed}`

  try {
    const parsed = new URL(candidate)
    const explicitPort = parsed.port ? Number(parsed.port) : parsed.protocol === 'https:' ? 443 : 80
    if (!Number.isInteger(explicitPort) || explicitPort < 1 || explicitPort > 65535) {
      return null
    }
    const pathWithQuery = `${parsed.pathname || '/'}${parsed.search}${parsed.hash}`
    return {
      port: explicitPort,
      path: normalizePath(pathWithQuery),
    }
  } catch {
    return null
  }
}

function resolveInitialTarget(props: Pick<BrowserPreviewEmbedProps, 'initialAddress' | 'initialPort' | 'initialPath'>): ParsedPortTarget | null {
  if (props.initialAddress) {
    const parsed = parseContainerAddress(props.initialAddress)
    if (parsed) return parsed
  }
  if (
    typeof props.initialPort === 'number'
    && Number.isInteger(props.initialPort)
    && props.initialPort >= 1
    && props.initialPort <= 65535
  ) {
    return {
      port: props.initialPort,
      path: normalizePath(props.initialPath ?? '/'),
    }
  }
  return null
}

export function BrowserPreviewEmbed({
  botId,
  teamId,
  initialPort,
  initialPath,
  initialAddress,
  isActive = true,
  className,
}: BrowserPreviewEmbedProps) {
  const m = useMessages()
  const host = getBrowserHost()
  const runtimeConfig = host.getRuntimeConfig()
  const nativePreview = runtimeConfig.capabilities.browserPreview ? host.browserPreview : undefined
  const rawInstanceId = useId()
  const previewInstanceKey = rawInstanceId.replace(/[^a-zA-Z0-9_-]/g, '') || 'preview'

  const surfaceRef = useRef<HTMLDivElement | null>(null)
  const surfaceControllerRef = useRef<NativePreviewSurfaceController | null>(null)
  const initialTarget = resolveInitialTarget({ initialAddress, initialPort, initialPath })
  const [addressInput, setAddressInput] = useState(
    initialTarget ? formatAddress(initialTarget.port, initialTarget.path) : '',
  )
  const [activeTarget, setActiveTarget] = useState<ParsedPortTarget | null>(initialTarget)
  const [reloadNonce, setReloadNonce] = useState(0)
  const [sessionState, setSessionState] = useState<BrowserSessionState | null>(null)
  const [inputErrorState, setInputErrorState] = useState<InputErrorState | null>(null)
  const [snapshotState, setSnapshotState] = useState<{
    previewId: string
    dataUrl: string
  } | null>(null)

  const currentRequestKey = activeTarget
    ? `${botId}:${teamId ?? ''}:${activeTarget.port}:${activeTarget.path}:${reloadNonce}`
    : ''
  const inputErrorScopeKey = `${botId}:${teamId ?? ''}:${currentRequestKey}`
  const activeInputError =
    inputErrorState && inputErrorState.scopeKey === inputErrorScopeKey
      ? inputErrorState.message
      : ''
  const matchedSession =
    currentRequestKey && sessionState && sessionState.requestKey === currentRequestKey
      ? sessionState
      : null
  const effectiveSessionId = matchedSession?.sessionId ?? ''
  const effectiveLaunchUrl = matchedSession?.launchUrl ?? ''
  const effectiveSessionError = activeInputError || (matchedSession?.error ?? '')
  const isStarting = Boolean(currentRequestKey) && matchedSession === null

  const nativeLaunchUrl =
    nativePreview && effectiveLaunchUrl && !effectiveSessionError
      ? resolvePreviewLaunchUrl(effectiveLaunchUrl, runtimeConfig.publicOrigin)
      : ''
  const nativePreviewId =
    nativePreview && nativeLaunchUrl
      ? `bp-${previewInstanceKey}-${reloadNonce}${effectiveSessionId ? `-${effectiveSessionId.slice(0, 16)}` : ''}`
      : ''
  const visibleSnapshotUrl =
    isActive && nativePreviewId && snapshotState && snapshotState.previewId === nativePreviewId
      ? snapshotState.dataUrl
      : ''

  const createSessionMutation = useCreateContainerBrowserSessionMutation()
  const keepaliveSessionMutation = useKeepaliveContainerBrowserSessionMutation()
  const deleteSessionMutation = useDeleteContainerBrowserSessionMutation()

  const createMutateRef = useRef(createSessionMutation.mutateAsync)
  const keepaliveMutateRef = useRef(keepaliveSessionMutation.mutateAsync)
  const deleteMutateRef = useRef(deleteSessionMutation.mutateAsync)

  useEffect(() => {
    createMutateRef.current = createSessionMutation.mutateAsync
    keepaliveMutateRef.current = keepaliveSessionMutation.mutateAsync
    deleteMutateRef.current = deleteSessionMutation.mutateAsync
  }, [
    createSessionMutation.mutateAsync,
    keepaliveSessionMutation.mutateAsync,
    deleteSessionMutation.mutateAsync,
  ])

  // Manage remote browser proxy session lifecycle & periodic keepalive.
  useEffect(() => {
    if (!activeTarget || !currentRequestKey) return

    const requestKey = currentRequestKey
    let disposed = false
    let currentSessionId = ''
    let keepaliveTimer: ReturnType<typeof setInterval> | null = null

    const cleanupSession = () => {
      if (keepaliveTimer) {
        clearInterval(keepaliveTimer)
        keepaliveTimer = null
      }
      if (currentSessionId) {
        const idToDelete = currentSessionId
        currentSessionId = ''
        void deleteMutateRef.current({
          botId,
          sessionId: idToDelete,
          teamId,
        }).catch(() => {})
      }
    }

    const start = async () => {
      try {
        const response = (await createMutateRef.current({
          botId,
          teamId,
          body: {
            port: activeTarget.port,
            path: activeTarget.path,
          },
        })) as BrowserSessionResponse | undefined

        const nextId = response?.id?.trim() ?? ''
        if (disposed) {
          if (nextId) {
            void deleteMutateRef.current({
              botId,
              sessionId: nextId,
              teamId,
            }).catch(() => {})
          }
          return
        }

        if (!nextId) {
          setSessionState({
            requestKey,
            sessionId: '',
            launchUrl: '',
            error: getMessages().chat_browser_status_error(),
          })
          return
        }

        currentSessionId = nextId
        const nextUrl = response?.url?.trim() || browserSessionLaunchUrl(nextId)
        setSessionState({
          requestKey,
          sessionId: nextId,
          launchUrl: nextUrl,
          error: '',
        })

        keepaliveTimer = setInterval(() => {
          if (disposed || !currentSessionId) return
          void keepaliveMutateRef.current({
            botId,
            sessionId: currentSessionId,
            teamId,
          }).catch((error: unknown) => {
            if (disposed || currentSessionId !== nextId) return
            const status = apiErrorStatus(error)
            if (status !== 401 && status !== 403 && status !== 404 && status !== 410) return
            // Keep transient network errors recoverable, but retire expired or revoked sessions.
            cleanupSession()
            setSessionState({
              requestKey,
              sessionId: '',
              launchUrl: '',
              error: resolveApiErrorMessage(error, getMessages().chat_browser_status_error()),
            })
          })
        }, KEEPALIVE_INTERVAL_MS)
      } catch (error) {
        if (disposed) return
        setSessionState({
          requestKey,
          sessionId: '',
          launchUrl: '',
          error: resolveApiErrorMessage(error, getMessages().chat_browser_status_error()),
        })
      }
    }

    void start()

    return () => {
      disposed = true
      cleanupSession()
    }
  }, [activeTarget, botId, currentRequestKey, reloadNonce, teamId])

  useEffect(() => {
    if (!nativePreview || !nativePreviewId || !nativeLaunchUrl) return
    const requestKey = currentRequestKey
    return openNativePreview({
      bridge: nativePreview,
      previewId: nativePreviewId,
      url: nativeLaunchUrl,
      onReady: () => {
        surfaceControllerRef.current?.syncNow(true)
      },
      onError: (error) => {
        const message = resolveApiErrorMessage(error, getMessages().chat_browser_status_error())
        setSessionState((prev) =>
          prev && prev.requestKey === requestKey
            ? { ...prev, error: message }
            : prev,
        )
      },
    })
  }, [currentRequestKey, nativeLaunchUrl, nativePreview, nativePreviewId])

  useEffect(() => {
    if (!nativePreview || !nativePreviewId) return
    if (!isActive) {
      void nativePreview.layout(nativePreviewId, null).catch(() => {})
      return
    }
    const controller = attachNativePreviewSurface({
      bridge: nativePreview,
      previewId: nativePreviewId,
      getSurface: () => surfaceRef.current,
      onSnapshotChange: (dataUrl) => {
        setSnapshotState(dataUrl ? { previewId: nativePreviewId, dataUrl } : null)
      },
    })
    surfaceControllerRef.current = controller
    return () => {
      if (surfaceControllerRef.current === controller) {
        surfaceControllerRef.current = null
      }
      controller.dispose()
    }
  }, [isActive, nativePreview, nativePreviewId])

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const parsed = parseContainerAddress(addressInput)
    if (!parsed) {
      setInputErrorState({
        scopeKey: inputErrorScopeKey,
        message: m.v15_workspace_enterUrlOrPort(),
      })
      return
    }
    setAddressInput(formatAddress(parsed.port, parsed.path))
    setInputErrorState(null)
    setSessionState(null)
    setSnapshotState(null)
    setActiveTarget(parsed)
    setReloadNonce((value) => value + 1)
  }

  const handleRefresh = () => {
    if (!activeTarget) return
    setInputErrorState(null)
    setSessionState(null)
    setSnapshotState(null)
    setReloadNonce((value) => value + 1)
  }

  const handleOpenExternal = () => {
    if (!effectiveLaunchUrl) return
    const targetUrl = resolvePreviewLaunchUrl(effectiveLaunchUrl, runtimeConfig.publicOrigin)
    if (!targetUrl) return
    void host.openExternal(targetUrl)
  }

  return (
    <div
      className={cn(
        'flex h-full w-full flex-col overflow-hidden bg-page text-ink',
        className,
      )}
    >
      {/* Single-line minimal address bar matching Demo (bg-page + rounded-full pill) */}
      <form
        onSubmit={handleSubmit}
        className="flex items-center gap-2 border-b border-line bg-page px-3 py-2"
      >
        <IconButton
          label={m.chat_browser_refresh()}
          size="sm"
          disabled={!activeTarget || isStarting}
          onClick={handleRefresh}
        >
          <RefreshCw size={13} aria-hidden="true" />
        </IconButton>

        <Input
          size="sm"
          className="min-w-0 flex-1"
          leading={<Globe size={13} aria-hidden="true" />}
          value={addressInput}
          onValueChange={setAddressInput}
          placeholder={m.chat_browser_placeholder()}
          aria-label={m.chat_browser_address()}
          autoCapitalize="off"
          spellCheck={false}
        />

        <IconButton
          label={m.common_open()}
          size="sm"
          disabled={!effectiveLaunchUrl}
          onClick={handleOpenExternal}
        >
          <SquareArrowOutUpRight size={13} aria-hidden="true" />
        </IconButton>
      </form>

      {/* Preview body */}
      <div className="relative min-h-0 flex-1 overflow-hidden bg-page">
        {effectiveLaunchUrl && !effectiveSessionError ? (
          nativePreview ? (
            <div
              ref={surfaceRef}
              data-native-browser-preview={nativePreviewId}
              // A native view sits above the drawer's resize handle, which overlaps its pane by 1px.
              className="relative mx-px h-full bg-page"
            >
              {visibleSnapshotUrl ? (
                <img
                  src={visibleSnapshotUrl}
                  alt={activeTarget ? `localhost:${activeTarget.port}` : m.chat_browser_title()}
                  draggable={false}
                  className="pointer-events-none absolute inset-0 h-full w-full object-fill select-none"
                />
              ) : null}
            </div>
          ) : (
            <iframe
              key={`${effectiveSessionId}-${reloadNonce}`}
              src={effectiveLaunchUrl}
              title={activeTarget ? `localhost:${activeTarget.port}` : m.chat_browser_title()}
              className="h-full w-full border-0 bg-page"
              sandbox="allow-scripts allow-same-origin allow-forms allow-popups allow-downloads allow-modals"
            />
          )
        ) : (
          <div className="flex h-full w-full flex-col items-center justify-center gap-3 px-6 text-center">
            <p role={effectiveSessionError ? 'alert' : isStarting ? 'status' : undefined} className="text-[13px] text-ink-3">
              {isStarting && !effectiveSessionError
                ? m.chat_browser_status_connecting()
                : effectiveSessionError || m.v15_workspace_enterUrlOrPort()}
            </p>
            {effectiveSessionError && activeTarget ? (
              <Button
                size="xs"
                variant="secondary"
                leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
                onClick={handleRefresh}
              >
                {m.common_retry()}
              </Button>
            ) : null}
          </div>
        )}
      </div>
    </div>
  )
}

export default BrowserPreviewEmbed
