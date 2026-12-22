import { workspaceExtensions, type DisplayStatus, type DisplayConnection } from '@/data/edition-extensions'
import {
  useEffect,
  useEffectEvent,
  useRef,
  useState,
  type ClipboardEvent,
  type CompositionEvent,
  type FormEvent,
  type KeyboardEvent,
  type MouseEvent,
  type RefObject,
  type WheelEvent,
} from 'react'
import RFB from '@novnc/novnc'
import {
  ClipboardPaste,
  Maximize2,
  Minimize2,
  Play,
  RefreshCw,
} from 'lucide-react'
import { Button, IconButton, PanePlaceholder, Progress, cn } from '@memohai/ui'
import {
  getPublicOrigin,
  openDisplayPrepareStream,
  resolveApiErrorMessage,
  useContainerDisplayQuery,
  useContainerDisplayWebrtcOfferMutation,
  useDeleteContainerDisplaySessionMutation,
  useServerCapabilitiesQuery,
  useWorkspaceSessionKey,
} from '@/data'
import { type Messages, getMessages, useMessages } from '@/infra/i18n'
import {
  KEYSYM_CONTROL,
  KEYSYM_SHIFT,
  MAX_CLIPBOARD_BYTES,
  createDisplayInput,
  createDisplayKeyboard,
  createDisplayTextInput,
  decodeClipboardMessage,
  encodeClipboardPaste,
  isMacPlatform,
  pointerButtonBit,
  resolveVideoPoint,
  type DisplayInputPayload,
} from './display-input'

export type DesktopConnectionStatus =
  | 'loading'
  | 'preparing'
  | 'connecting'
  | 'connected'
  | 'disconnected'
  | 'unavailable'
  | 'error'

export interface DesktopEmbedProps {
  /** Read one frame without taking input, resizing the desktop or syncing the clipboard. */
  onPreview?: (host: HTMLElement | null) => void
  botId: string
  teamId?: string
  className?: string
}

const ICE_GATHERING_TIMEOUT_MS = 1500
const STATS_POLL_INTERVAL_MS = 1000

interface PrepareProgressState {
  readonly step: string
  readonly percent: number | null
  readonly message: string
}

interface WebRtcStatsSnapshot {
  readonly resolution: string | null
  readonly fps: number | null
  readonly bitrateKbps: number | null
  readonly rttMs: number | null
  readonly codec: string | null
}

interface PrevBytesSample {
  readonly bytesReceived: number
  readonly timestamp: number
}

function asFiniteNumber(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

function resolveWebRtcCandidateHost(): string | undefined {
  const publicOrigin = getPublicOrigin()
  if (publicOrigin) {
    try {
      const parsed = new URL(publicOrigin)
      if ((parsed.protocol === 'http:' || parsed.protocol === 'https:') && parsed.hostname) {
        return parsed.hostname
      }
    } catch {
      // Fall through to window.location check.
    }
  }
  if (typeof window !== 'undefined' && window.location) {
    if (window.location.protocol === 'http:' || window.location.protocol === 'https:') {
      return window.location.hostname || undefined
    }
  }
  return undefined
}

function extractWebRtcStats(
  report: RTCStatsReport,
  prevSample: PrevBytesSample | null,
  video: HTMLVideoElement | null,
): { snapshot: WebRtcStatsSnapshot; nextSample: PrevBytesSample | null } {
  let inboundVideo: Record<string, unknown> | null = null
  let selectedPairId: string | null = null
  let bestCandidatePair: Record<string, unknown> | null = null
  let fallbackCandidatePair: Record<string, unknown> | null = null

  report.forEach((rawStat) => {
    const stat = rawStat as unknown as Record<string, unknown>
    const type = stat.type
    if (
      type === 'inbound-rtp'
      && (stat.kind === 'video' || stat.mediaType === 'video')
      && !inboundVideo
    ) {
      inboundVideo = stat
    } else if (type === 'transport' && typeof stat.selectedCandidatePairId === 'string') {
      selectedPairId = stat.selectedCandidatePairId
    } else if (type === 'candidate-pair') {
      const rtt = asFiniteNumber(stat.currentRoundTripTime)
      if (stat.state === 'succeeded' && (stat.nominated === true || stat.selected === true)) {
        bestCandidatePair = stat
      } else if (stat.state === 'succeeded' && rtt !== null && !fallbackCandidatePair) {
        fallbackCandidatePair = stat
      }
    }
  })

  const videoStat = inboundVideo as Record<string, unknown> | null
  const frameWidth = asFiniteNumber(videoStat?.frameWidth)
  const frameHeight = asFiniteNumber(videoStat?.frameHeight)
  let resolution: string | null = null
  if (frameWidth && frameWidth > 0 && frameHeight && frameHeight > 0) {
    resolution = `${Math.round(frameWidth)}×${Math.round(frameHeight)}`
  } else if (video && video.videoWidth > 0 && video.videoHeight > 0) {
    resolution = `${video.videoWidth}×${video.videoHeight}`
  }

  const fpsRaw = asFiniteNumber(videoStat?.framesPerSecond)
  const fps = fpsRaw !== null ? Math.round(fpsRaw) : null

  const bytesReceived = asFiniteNumber(videoStat?.bytesReceived)
  const timestamp = asFiniteNumber(videoStat?.timestamp)
  let bitrateKbps: number | null = null
  let nextSample = prevSample
  if (bytesReceived !== null && timestamp !== null) {
    if (
      prevSample !== null
      && timestamp > prevSample.timestamp
      && bytesReceived >= prevSample.bytesReceived
    ) {
      const deltaBytes = bytesReceived - prevSample.bytesReceived
      const deltaSeconds = (timestamp - prevSample.timestamp) / 1000
      bitrateKbps = Math.round((deltaBytes * 8) / deltaSeconds / 1000)
    }
    nextSample = { bytesReceived, timestamp }
  }

  let codec: string | null = null
  if (typeof videoStat?.codecId === 'string') {
    const codecStat = report.get(videoStat.codecId) as unknown as Record<string, unknown> | undefined
    if (typeof codecStat?.mimeType === 'string' && codecStat.mimeType) {
      codec = codecStat.mimeType.replace(/^video\//i, '')
    }
  }

  const selectedPairStat = selectedPairId
    ? (report.get(selectedPairId) as unknown as Record<string, unknown> | undefined)
    : undefined
  const activePair = selectedPairStat ?? bestCandidatePair ?? fallbackCandidatePair
  const rttSeconds = asFiniteNumber(activePair?.currentRoundTripTime)
  const rttMs = rttSeconds !== null ? Math.round(rttSeconds * 1000) : null

  return {
    snapshot: {
      resolution,
      fps,
      bitrateKbps,
      rttMs,
      codec,
    },
    nextSample,
  }
}

async function readWebRtcStatsSample(
  pc: RTCPeerConnection,
  prevSample: PrevBytesSample | null,
  video: HTMLVideoElement | null,
): Promise<{ snapshot: WebRtcStatsSnapshot; nextSample: PrevBytesSample | null } | null> {
  try {
    const report = await pc.getStats()
    return extractWebRtcStats(report, prevSample, video)
  } catch {
    return null
  }
}

function prepareStepMessage(step: string, fallbackMessage: string, m: Messages): string {
  switch (step) {
    case 'checking':
      return m.chat_display_prepare_checking()
    case 'toolkit':
      return m.chat_display_prepare_toolkit()
    case 'system':
      return m.chat_display_prepare_system()
    case 'installing':
      return m.chat_display_prepare_installing()
    case 'browser':
      return m.chat_display_prepare_browser()
    case 'starting':
      return m.chat_display_prepare_starting()
    case 'desktop':
      return m.chat_display_prepare_desktop()
    case 'styling':
      return m.chat_display_prepare_styling()
    case 'complete':
      return m.chat_display_prepare_complete()
    default:
      return fallbackMessage || m.chat_display_prepare_default()
  }
}

function DesktopLoadingState({
  status,
  prepareProgress,
  connectStage,
  statusMessage,
  m,
}: {
  readonly status: 'loading' | 'preparing' | 'connecting'
  readonly prepareProgress: PrepareProgressState | null
  readonly connectStage: 'negotiating' | 'buffering'
  readonly statusMessage: string
  readonly m: Messages
}) {
  if (status === 'preparing') {
    // Preparation streams a real step and percentage, so the bar replaces the spinner.
    const percent = prepareProgress?.percent ?? null
    return (
      <div className="flex w-full max-w-64 flex-col gap-2.5">
        <div className="flex items-baseline justify-between gap-3 text-[13px] text-ink-3">
          <span className="truncate">
            {prepareStepMessage(prepareProgress?.step ?? '', prepareProgress?.message || statusMessage, m)}
          </span>
          {percent !== null && <span className="shrink-0 tabular-nums">{percent}%</span>}
        </div>
        <Progress value={percent} size="sm" aria-label={m.v15_desktop_statusPreparing()} />
      </div>
    )
  }

  return (
    <PanePlaceholder loading>
      {status === 'loading'
        ? m.v15_desktop_statusChecking()
        : connectStage === 'buffering'
          ? m.chat_display_status_buffering()
          : statusMessage || m.chat_display_status_connecting()}
    </PanePlaceholder>
  )
}

function mapRuntimeStatus(status: DisplayStatus): DesktopConnectionStatus {
  switch (status) {
    case 'idle':
    case 'connecting':
      return 'connecting'
    case 'connected':
      return 'connected'
    case 'disconnected':
      return 'disconnected'
    case 'unavailable':
      return 'unavailable'
  }
}

function statusLabel(status: DesktopConnectionStatus, m: Messages): string {
  switch (status) {
    case 'loading':
      return m.v15_desktop_statusChecking()
    case 'preparing':
      return m.v15_desktop_statusPreparing()
    case 'connecting':
      return m.v15_desktop_statusConnecting()
    case 'connected':
      return m.v15_desktop_statusConnected()
    case 'disconnected':
      return m.v15_desktop_statusDisconnected()
    case 'unavailable':
      return m.v15_desktop_statusUnavailable()
    case 'error':
      return m.v15_desktop_statusError()
  }
}

function waitForIceGatheringComplete(pc: RTCPeerConnection): Promise<void> {
  if (pc.iceGatheringState === 'complete') return Promise.resolve()
  return new Promise((resolve) => {
    const finish = () => {
      clearTimeout(timer)
      pc.removeEventListener('icegatheringstatechange', onChange)
      resolve()
    }
    const onChange = () => {
      if (pc.iceGatheringState === 'complete') finish()
    }
    const timer = setTimeout(finish, ICE_GATHERING_TIMEOUT_MS)
    pc.addEventListener('icegatheringstatechange', onChange)
  })
}

async function runPrepareDisplayStream(params: {
  botId: string
  teamId?: string
  controller: AbortController
  onProgress: (progress: PrepareProgressState) => void
  onStatusMessage: (msg: string) => void
  onCompleted: () => Promise<void>
  onFinished: () => void
}): Promise<void> {
  try {
    const { stream } = await openDisplayPrepareStream(params.botId, undefined, {
      signal: params.controller.signal,
      teamId: params.teamId,
    })
    for await (const event of stream) {
      if (params.controller.signal.aborted) break
      const step = typeof event.step === 'string' ? event.step : ''
      const message = typeof event.message === 'string' ? event.message : ''
      const percent =
        typeof event.percent === 'number' && Number.isFinite(event.percent)
          ? Math.max(0, Math.min(100, Math.round(event.percent)))
          : null
      if (event.type === 'complete') {
        params.onProgress({
          step: step || 'complete',
          percent: 100,
          message,
        })
      } else if (step || message || percent !== null) {
        params.onProgress({
          step,
          percent,
          message,
        })
      }
      if (message) {
        params.onStatusMessage(message)
      }
    }
    if (!params.controller.signal.aborted) {
      await params.onCompleted()
    }
  } catch (error) {
    if (!params.controller.signal.aborted) {
      params.onStatusMessage(
        resolveApiErrorMessage(error, getMessages().v15_desktop_prepareFailed()),
      )
    }
  } finally {
    params.onFinished()
  }
}

interface DesktopInputPipelineRefs {
  readonly rfbTransportRef: RefObject<boolean>
  readonly rfbRef: RefObject<RFB | null>
  readonly rfbReadyRef: RefObject<boolean>
  readonly runtimeConnRef: RefObject<DisplayConnection | null>
  readonly dataChannelRef: RefObject<RTCDataChannel | null>
  readonly keyboardRef: RefObject<HTMLTextAreaElement | null>
  readonly pasteWithShiftRef: RefObject<boolean>
}

interface DesktopInputPipeline {
  readonly isInputReady: () => boolean
  readonly orderedInput: ReturnType<typeof createDisplayInput>
  readonly keyboard: ReturnType<typeof createDisplayKeyboard>
  readonly textInput: ReturnType<typeof createDisplayTextInput>
  readonly cancelTextInput: () => void
  readonly releaseKeyboard: () => void
}

function createDesktopInputPipeline(refs: DesktopInputPipelineRefs): DesktopInputPipeline {
  const isInputReady = () => {
    if (refs.rfbTransportRef.current) {
      return refs.rfbReadyRef.current && Boolean(refs.runtimeConnRef.current?.inputReady())
    }
    return refs.dataChannelRef.current?.readyState === 'open'
  }

  const sendRaw = (payload: DisplayInputPayload) => {
    if (refs.rfbTransportRef.current) {
      if (payload.type === 'key') {
        refs.rfbRef.current?.sendKey(payload.keysym as number, null, payload.down as boolean)
      }
      return
    }
    const channel = refs.dataChannelRef.current
    if (channel?.readyState === 'open') {
      channel.send(JSON.stringify(payload))
    }
  }

  const orderedInput = createDisplayInput(sendRaw)
  const keyboard = createDisplayKeyboard({
    mac: isMacPlatform(),
    active: isInputReady,
    send: (event) => orderedInput.input(event as unknown as DisplayInputPayload),
    pasteShortcut: (shift) => {
      refs.pasteWithShiftRef.current = shift
    },
  })
  const textInput = createDisplayTextInput({
    active: () =>
      isInputReady()
      && typeof document !== 'undefined'
      && document.hasFocus()
      && document.activeElement === refs.keyboardRef.current,
    release: () => keyboard.release(),
    text: (value) => keyboard.text(value),
  })

  const cancelTextInput = () => {
    textInput.cancel()
    if (refs.keyboardRef.current) refs.keyboardRef.current.value = ''
  }

  const releaseKeyboard = () => {
    cancelTextInput()
    orderedInput.cancel()
    keyboard.release()
    refs.pasteWithShiftRef.current = false
  }

  return {
    isInputReady,
    orderedInput,
    keyboard,
    textInput,
    cancelTextInput,
    releaseKeyboard,
  }
}

export function DesktopEmbed({
  botId,
  teamId,
  className,
  onPreview,
}: DesktopEmbedProps) {
  const previewOnly = Boolean(onPreview)
  const m = useMessages()
  const rootRef = useRef<HTMLDivElement | null>(null)
  const previewHostRef = useRef<HTMLSpanElement>(null)
  const canvasHostRef = useRef<HTMLDivElement | null>(null)
  const videoRef = useRef<HTMLVideoElement | null>(null)
  const keyboardRef = useRef<HTMLTextAreaElement | null>(null)
  const rfbRef = useRef<RFB | null>(null)
  const rfbReadyRef = useRef(false)
  const runtimeConnRef = useRef<DisplayConnection | null>(null)
  const pcRef = useRef<RTCPeerConnection | null>(null)
  const dataChannelRef = useRef<RTCDataChannel | null>(null)
  const prepareAbortRef = useRef<AbortController | null>(null)
  const pointerMaskRef = useRef(0)
  const lastPointerPointRef = useRef<{ x: number; y: number } | null>(null)
  const pasteWithShiftRef = useRef(false)
  const inputPipelineRef = useRef<DesktopInputPipeline | null>(null)

  const [reconnectNonce, setReconnectNonce] = useState(0)
  const [frameReady, setFrameReady] = useState(false)
  const [connectionStatus, setConnectionStatus] = useState<DesktopConnectionStatus>('connecting')
  const [connectStage, setConnectStage] = useState<'negotiating' | 'buffering'>('negotiating')
  const [statusMessage, setStatusMessage] = useState('')
  const [isFullscreen, setIsFullscreen] = useState(false)
  const [isPreparing, setIsPreparing] = useState(false)
  const [prepareProgress, setPrepareProgress] = useState<PrepareProgressState | null>(null)
  const [showStatsHud, setShowStatsHud] = useState(false)
  const [webRtcStats, setWebRtcStats] = useState<WebRtcStatsSnapshot | null>(null)
  const [clipboardFeedback, setClipboardFeedback] = useState('')
  const [keyboardPosition, setKeyboardPosition] = useState({ left: '0px', top: '0px' })

  const scope = useWorkspaceSessionKey()
  const capabilitiesQuery = useServerCapabilitiesQuery({ teamId })
  const isCapabilitiesPending = capabilitiesQuery.isPending && !capabilitiesQuery.data
  const createDisplay = workspaceExtensions().createDisplay
  const rfbTransport = Boolean(createDisplay) && capabilitiesQuery.data?.cloudRuntime === true
  const isWebRtcTransport = !rfbTransport

  const displayQuery = useContainerDisplayQuery(botId, {
    teamId,
    enabled: !isCapabilitiesPending && isWebRtcTransport,
  })
  const webrtcOfferMutation = useContainerDisplayWebrtcOfferMutation()
  const deleteDisplaySessionMutation = useDeleteContainerDisplaySessionMutation()
  const webrtcOfferMutateRef = useRef(webrtcOfferMutation.mutateAsync)
  const deleteDisplaySessionMutateRef = useRef(deleteDisplaySessionMutation.mutateAsync)

  const displayInfo = displayQuery.data
  const isDisplayReady =
    !isCapabilitiesPending
    && (rfbTransport
      || (!displayQuery.isPending
        && !displayQuery.isError
        && displayInfo?.available !== false
        && displayInfo?.enabled !== false
        && (displayInfo?.desktop_available !== false || displayInfo?.running === true)))

  const effectiveStatus: DesktopConnectionStatus = isPreparing
    ? 'preparing'
    : isCapabilitiesPending || (isWebRtcTransport && displayQuery.isPending)
      ? 'loading'
      : isWebRtcTransport && displayQuery.isError
        ? 'error'
        : !isDisplayReady
          ? 'unavailable'
          : connectionStatus === 'connected' && !frameReady
            ? 'connecting'
            : connectionStatus

  const rfbTransportRef = useRef(rfbTransport)
  useEffect(() => {
    rfbTransportRef.current = rfbTransport
  }, [rfbTransport])

  useEffect(() => {
    webrtcOfferMutateRef.current = webrtcOfferMutation.mutateAsync
    deleteDisplaySessionMutateRef.current = deleteDisplaySessionMutation.mutateAsync
  }, [webrtcOfferMutation.mutateAsync, deleteDisplaySessionMutation.mutateAsync])

  // Input pipeline shared across noVNC (keyboard/IME) and OSS WebRTC (pointer + keyboard/IME),
  // plus fullscreen state and global blur / pointerdown IME cancellation.
  useEffect(() => {
    if (previewOnly) return
    const pipeline = createDesktopInputPipeline({
      rfbTransportRef,
      rfbRef,
      rfbReadyRef,
      runtimeConnRef,
      dataChannelRef,
      keyboardRef,
      pasteWithShiftRef,
    })
    inputPipelineRef.current = pipeline

    if (typeof document === 'undefined' || typeof window === 'undefined') {
      return () => {
        pipeline.releaseKeyboard()
        if (inputPipelineRef.current === pipeline) {
          inputPipelineRef.current = null
        }
      }
    }
    const handleFullscreenChange = () => {
      setIsFullscreen(Boolean(document.fullscreenElement && document.fullscreenElement === rootRef.current))
    }
    const handlePointerDown = () => {
      pipeline.cancelTextInput()
    }
    const handleWindowBlur = () => {
      pipeline.releaseKeyboard()
    }
    document.addEventListener('fullscreenchange', handleFullscreenChange)
    window.addEventListener('pointerdown', handlePointerDown, true)
    window.addEventListener('blur', handleWindowBlur)
    return () => {
      document.removeEventListener('fullscreenchange', handleFullscreenChange)
      window.removeEventListener('pointerdown', handlePointerDown, true)
      window.removeEventListener('blur', handleWindowBlur)
      pipeline.releaseKeyboard()
      if (inputPipelineRef.current === pipeline) {
        inputPipelineRef.current = null
      }
    }
  }, [previewOnly])

  // Abort any in-flight display preparation stream on unmount.
  useEffect(() => {
    return () => {
      prepareAbortRef.current?.abort()
      prepareAbortRef.current = null
    }
  }, [])

  // noVNC/RFB transport via DisplayConnection.
  useEffect(() => {
    if (!isDisplayReady || !rfbTransport || !createDisplay || !scope) return
    const host = previewOnly ? previewHostRef.current : canvasHostRef.current
    if (!host) return

    let disposed = false
    let activeSocket: WebSocket | null = null
    let rfb: RFB | null = null

    const connection = createDisplay(botId, { teamId, scope })
    runtimeConnRef.current = connection
    connection.addRef()

    const detachRfb = () => {
      rfbReadyRef.current = false
      inputPipelineRef.current?.releaseKeyboard()
      if (rfb) {
        try {
          rfb.disconnect()
        } catch {
          // Ignore disconnect error during teardown.
        }
        rfb = null
      }
      rfbRef.current = null
      host.replaceChildren()
    }

    const attachRfb = (socket: WebSocket) => {
      if (disposed || socket === activeSocket) return
      activeSocket = socket
      detachRfb()

      try {
        const instance = new RFB(host, socket, { shared: true })
        instance.scaleViewport = true
        instance.clipViewport = false
        instance.resizeSession = !previewOnly
        instance.viewOnly = previewOnly
        // Hidden textarea owns keyboard & CJK IME; noVNC owns rendering & pointers.
        instance.focusOnClick = false
        instance.background = 'var(--page)'

        const canvas = host.querySelector('canvas')
        if (canvas) {
          canvas.tabIndex = -1
          canvas.setAttribute('data-novnc', 'true')
        }

        instance.addEventListener('connect', () => {
          if (disposed || rfb !== instance) return
          setFrameReady(false)
          rfbReadyRef.current = true
          inputPipelineRef.current?.keyboard.reset()
          setConnectionStatus('connected')
          setStatusMessage('')
        })

        instance.addEventListener('disconnect', (event) => {
          if (disposed || rfb !== instance) return
          rfbReadyRef.current = false
          inputPipelineRef.current?.releaseKeyboard()
          setConnectStage('negotiating')
          setConnectionStatus('disconnected')
          setStatusMessage(
            event.detail?.clean
              ? getMessages().v15_desktop_disconnectedClean()
              : getMessages().v15_desktop_disconnectedUnexpected(),
          )
        })

        instance.addEventListener('securityfailure', (event) => {
          if (disposed || rfb !== instance) return
          rfbReadyRef.current = false
          setConnectionStatus('error')
          setStatusMessage(event.detail?.reason || getMessages().v15_desktop_authFailed())
        })

        instance.addEventListener('clipboard', (event) => {
          if (disposed || previewOnly) return
          const text = event.detail?.text
          if (text && typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
            void navigator.clipboard.writeText(text).catch(() => {})
          }
        })

        rfb = instance
        rfbRef.current = instance
        setConnectStage('buffering')
      } catch (error) {
        rfbReadyRef.current = false
        setConnectionStatus('error')
        setStatusMessage(resolveApiErrorMessage(error, getMessages().v15_desktop_initCanvasFailed()))
      }
    }

    const syncFromConnection = () => {
      if (disposed) return
      if (connection.socket && connection.socket !== activeSocket) {
        attachRfb(connection.socket)
      }
      if (!rfb || connection.status !== 'connected') {
        setConnectionStatus(mapRuntimeStatus(connection.status))
      }
      if (connection.unavailableReason) {
        setStatusMessage(connection.unavailableReason)
      }
    }

    const unsubscribe = connection.subscribe(syncFromConnection)
    void connection.acquireConnection().then((ok) => {
      if (disposed) return
      if (!ok) {
        setConnectionStatus(mapRuntimeStatus(connection.status))
        setStatusMessage(connection.unavailableReason || getMessages().v15_desktop_connectFailed())
      }
    })

    return () => {
      disposed = true
      unsubscribe()
      detachRfb()
      if (runtimeConnRef.current === connection) {
        runtimeConnRef.current = null
      }
      connection.removeRef()
      connection.disconnect()
    }
  }, [botId, createDisplay, isDisplayReady, rfbTransport, reconnectNonce, scope, teamId, previewOnly])

  // WebRTC display transport (direct).
  useEffect(() => {
    if (!isDisplayReady || !isWebRtcTransport) return
    if (typeof RTCPeerConnection === 'undefined') {
      return
    }

    let disposed = false
    let sessionId = ''
    const videoEl = videoRef.current
    const pc = new RTCPeerConnection()
    pcRef.current = pc

    // Go server matches dc.Label() === 'display-input'.
    const inputChannel = previewOnly ? null : pc.createDataChannel('display-input', { ordered: true })
    dataChannelRef.current = inputChannel

    if (inputChannel) {
      inputChannel.onopen = () => {
        if (disposed || dataChannelRef.current !== inputChannel) return
        inputPipelineRef.current?.keyboard.reset()
      }

      inputChannel.onmessage = (event: MessageEvent) => {
        if (disposed || dataChannelRef.current !== inputChannel) return
        const msg = decodeClipboardMessage(event.data)
        if (msg?.type === 'clipboard' && typeof msg.text === 'string') {
          if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
            void navigator.clipboard.writeText(msg.text).catch(() => {})
          }
        } else if (msg?.type === 'clipboard_error') {
          setClipboardFeedback(getMessages().chat_display_clipboard_pasteFailed())
        }
      }

      inputChannel.onclose = () => {
        if (dataChannelRef.current === inputChannel) {
          dataChannelRef.current = null
        }
        inputPipelineRef.current?.releaseKeyboard()
      }
    }

    pc.addTransceiver('video', { direction: 'recvonly' })

    pc.ontrack = (event) => {
      if (disposed) return
      const video = videoEl ?? videoRef.current
      if (video) {
        const stream = event.streams[0] ?? new MediaStream([event.track])
        if (video.srcObject !== stream) {
          setFrameReady(false)
          video.srcObject = stream
        }
        void video.play().catch(() => {})
        setConnectionStatus('connected')
        setStatusMessage('')
      }
    }

    pc.onconnectionstatechange = () => {
      if (disposed) return
      const state = pc.connectionState
      if (state === 'connected') {
        setConnectionStatus('connected')
        setStatusMessage('')
      } else if (state === 'disconnected' || state === 'closed') {
        setConnectStage('negotiating')
        setConnectionStatus('disconnected')
        setStatusMessage(getMessages().v15_desktop_webrtcDisconnected())
      } else if (state === 'failed') {
        setConnectStage('negotiating')
        setConnectionStatus('error')
        setStatusMessage(getMessages().v15_desktop_webrtcFailed())
      }
    }

    const negotiate = async () => {
      try {
        const offer = await pc.createOffer()
        await pc.setLocalDescription(offer)
        await waitForIceGatheringComplete(pc)
        if (disposed || !pc.localDescription?.sdp) return

        const response = (await webrtcOfferMutateRef.current({
          botId,
          teamId,
          body: {
            sdp: pc.localDescription.sdp,
            type: pc.localDescription.type,
            candidate_host: resolveWebRtcCandidateHost(),
          },
        })) as { sdp?: string; type?: string; session_id?: string } | undefined

        if (disposed) {
          if (response?.session_id) {
            void deleteDisplaySessionMutateRef.current({
              botId,
              sessionId: response.session_id,
              teamId,
            }).catch(() => {})
          }
          return
        }

        if (!response?.sdp) {
          setConnectionStatus('error')
          setStatusMessage(getMessages().v15_desktop_webrtcMissingSdp())
          return
        }

        sessionId = response.session_id ?? ''
        await pc.setRemoteDescription({
          type: (response.type as RTCSdpType | undefined) ?? 'answer',
          sdp: response.sdp,
        })
        if (!disposed) {
          setConnectStage('buffering')
        }
      } catch (error) {
        if (disposed) return
        setConnectionStatus('error')
        setStatusMessage(resolveApiErrorMessage(error, getMessages().v15_desktop_webrtcHandshakeFailed()))
      }
    }

    void negotiate()

    return () => {
      disposed = true
      pointerMaskRef.current = 0
      lastPointerPointRef.current = null
      inputPipelineRef.current?.releaseKeyboard()
      if (dataChannelRef.current === inputChannel) {
        dataChannelRef.current = null
      }
      if (pcRef.current === pc) {
        pcRef.current = null
      }
      inputChannel?.close()
      pc.close()
      if (videoEl) {
        videoEl.srcObject = null
      }
      if (sessionId) {
        void deleteDisplaySessionMutateRef.current({
          botId,
          sessionId,
          teamId,
        }).catch(() => {})
      }
    }
  }, [botId, isDisplayReady, isWebRtcTransport, reconnectNonce, teamId, previewOnly])

  // Poll WebRTC peer connection stats every 1000ms while Shift+Right-Click HUD is enabled.
  useEffect(() => {
    if (!showStatsHud || !isWebRtcTransport || !isDisplayReady || typeof window === 'undefined') {
      return
    }

    let cancelled = false
    let prevSample: PrevBytesSample | null = null

    const pollOnce = async () => {
      const pc = pcRef.current
      if (!pc || pc.connectionState === 'closed') return
      const result = await readWebRtcStatsSample(pc, prevSample, videoRef.current)
      if (cancelled || !result) return
      prevSample = result.nextSample
      setWebRtcStats(result.snapshot)
    }

    void pollOnce()
    const timer = window.setInterval(() => {
      void pollOnce()
    }, STATS_POLL_INTERVAL_MS)

    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [isDisplayReady, isWebRtcTransport, reconnectNonce, showStatsHud])

  function focusKeyboard() {
    keyboardRef.current?.focus({ preventScroll: true })
  }

  function anchorKeyboardToClientPoint(clientX: number, clientY: number) {
    const bounds = rootRef.current?.getBoundingClientRect()
    if (!bounds) return
    setKeyboardPosition({
      left: `${clientX - bounds.left}px`,
      top: `${clientY - bounds.top}px`,
    })
  }

  function pasteTextToRemote(text: string, shift = false): boolean {
    const pipeline = inputPipelineRef.current
    if (!pipeline?.isInputReady()) return false
    if (new TextEncoder().encode(text).length > MAX_CLIPBOARD_BYTES) return false

    if (rfbTransport) {
      const rfb = rfbRef.current
      if (!rfb) return false
      pipeline.keyboard.release()
      const accepted = rfb.clipboardPasteFrom(text)
      if (accepted === false) return false
      rfb.sendKey(KEYSYM_CONTROL, null, true)
      if (shift) rfb.sendKey(KEYSYM_SHIFT, null, true)
      rfb.sendKey(0x76, null)
      if (shift) rfb.sendKey(KEYSYM_SHIFT, null, false)
      rfb.sendKey(KEYSYM_CONTROL, null, false)
      return true
    }

    const encoded = encodeClipboardPaste(text, shift)
    const channel = dataChannelRef.current
    if (!encoded || channel?.readyState !== 'open') return false
    try {
      channel.send(encoded)
      return true
    } catch {
      return false
    }
  }

  function sendWebRtcPointer(
    event: MouseEvent<HTMLVideoElement> | WheelEvent<HTMLVideoElement>,
    mask = pointerMaskRef.current,
  ) {
    const pipeline = inputPipelineRef.current
    if (!pipeline?.isInputReady()) return
    const point = resolveVideoPoint(videoRef.current, event.clientX, event.clientY)
    if (!point) return
    lastPointerPointRef.current = point
    pipeline.orderedInput.input({
      type: 'pointer',
      x: point.x,
      y: point.y,
      button_mask: mask,
    })
  }

  function handleVideoContextMenu(event: MouseEvent<HTMLElement>) {
    event.preventDefault()
    if (event.shiftKey) {
      const nextOpen = !showStatsHud
      setShowStatsHud(nextOpen)
      if (!nextOpen) {
        setWebRtcStats(null)
      }
    }
  }

  function handleVideoMouseDown(event: MouseEvent<HTMLVideoElement>) {
    event.preventDefault()
    if (event.button === 2 && event.shiftKey) return
    if (!inputPipelineRef.current?.isInputReady()) return
    if (!resolveVideoPoint(videoRef.current, event.clientX, event.clientY)) return
    anchorKeyboardToClientPoint(event.clientX, event.clientY)
    focusKeyboard()
    pointerMaskRef.current |= pointerButtonBit(event.button)
    sendWebRtcPointer(event)
  }

  function handleVideoMouseMove(event: MouseEvent<HTMLVideoElement>) {
    sendWebRtcPointer(event)
  }

  function handleVideoMouseUp(event: MouseEvent<HTMLVideoElement>) {
    event.preventDefault()
    if (
      event.button === 2
      && event.shiftKey
      && (pointerMaskRef.current & pointerButtonBit(event.button)) === 0
    ) {
      return
    }
    pointerMaskRef.current &= ~pointerButtonBit(event.button)
    sendWebRtcPointer(event)
  }

  function handleVideoMouseLeave(event: MouseEvent<HTMLVideoElement>) {
    pointerMaskRef.current = 0
    const point =
      resolveVideoPoint(videoRef.current, event.clientX, event.clientY)
      ?? lastPointerPointRef.current
    if (!point) return
    inputPipelineRef.current?.orderedInput.input({
      type: 'pointer',
      x: point.x,
      y: point.y,
      button_mask: 0,
    })
  }

  function handleVideoWheel(event: WheelEvent<HTMLVideoElement>) {
    event.preventDefault()
    const bit = event.deltaY < 0 ? 8 : 16
    sendWebRtcPointer(event, pointerMaskRef.current | bit)
    sendWebRtcPointer(event, pointerMaskRef.current)
  }

  function handleRfbMouseDownCapture(event: MouseEvent<HTMLDivElement>) {
    if (!inputPipelineRef.current?.isInputReady()) return
    anchorKeyboardToClientPoint(event.clientX, event.clientY)
    focusKeyboard()
  }

  function handleRemoteKeyDown(event: KeyboardEvent<HTMLElement>) {
    event.stopPropagation()
    const pipeline = inputPipelineRef.current
    if (!pipeline) return
    if (
      pipeline.textInput.keydown({
        key: event.key,
        code: event.code,
        keyCode: event.keyCode,
        isComposing: event.nativeEvent.isComposing,
      })
    ) {
      return
    }
    pipeline.keyboard.keydown(event)
  }

  function handleRemoteKeyUp(event: KeyboardEvent<HTMLElement>) {
    event.stopPropagation()
    event.preventDefault()
    const pipeline = inputPipelineRef.current
    if (!pipeline) return
    if (
      pipeline.textInput.keyup({
        key: event.key,
        code: event.code,
        keyCode: event.keyCode,
        isComposing: event.nativeEvent.isComposing,
      })
    ) {
      return
    }
    if (event.key.toLowerCase() === 'v') {
      pasteWithShiftRef.current = false
    }
    pipeline.keyboard.keyup(event)
  }

  function handleCompositionStart() {
    inputPipelineRef.current?.textInput.start()
  }

  function handleCompositionEnd(event: CompositionEvent<HTMLTextAreaElement>) {
    inputPipelineRef.current?.textInput.end(event.data)
    if (keyboardRef.current) keyboardRef.current.value = ''
  }

  function handleTextInput(event: FormEvent<HTMLTextAreaElement>) {
    const pipeline = inputPipelineRef.current
    if (!pipeline) return
    const nativeEvent = event.nativeEvent as InputEvent
    const target = event.currentTarget
    if (
      pipeline.textInput.input(
        nativeEvent.data ?? target.value,
        Boolean(nativeEvent.isComposing),
      )
    ) {
      target.value = ''
    }
  }

  function handleRemotePaste(event: ClipboardEvent<HTMLElement>) {
    event.preventDefault()
    const pipeline = inputPipelineRef.current
    if (!pipeline) return
    if (!event.clipboardData?.types.includes('text/plain')) return
    const text = event.clipboardData.getData('text/plain')
    const shift = pasteWithShiftRef.current
    pasteWithShiftRef.current = false
    if (text) {
      pipeline.orderedInput.cancel()
      const ok = pasteTextToRemote(text, shift)
      if (!ok) {
        setClipboardFeedback(m.chat_display_clipboard_pasteFailed())
      }
      pipeline.keyboard.restoreModifiers()
    }
  }

  const handleReconnect = () => {
    setFrameReady(false)
    setStatusMessage('')
    setConnectStage('negotiating')
    setConnectionStatus('connecting')
    if (isCapabilitiesPending || capabilitiesQuery.isError) {
      void capabilitiesQuery.refetch()
      return
    }
    if (isWebRtcTransport && (displayQuery.isError || !isDisplayReady)) {
      void displayQuery.refetch()
      return
    }
    setReconnectNonce((value) => value + 1)
  }

  const handlePrepareDisplay = () => {
    prepareAbortRef.current?.abort()
    const controller = new AbortController()
    prepareAbortRef.current = controller
    setIsPreparing(true)
    setPrepareProgress({ step: 'checking', percent: 5, message: '' })
    setStatusMessage('')
    void runPrepareDisplayStream({
      botId,
      teamId,
      controller,
      onProgress: setPrepareProgress,
      onStatusMessage: setStatusMessage,
      onCompleted: async () => {
        await displayQuery.refetch()
        setConnectStage('negotiating')
        setReconnectNonce((value) => value + 1)
      },
      onFinished: () => {
        if (prepareAbortRef.current === controller) {
          prepareAbortRef.current = null
        }
        setIsPreparing(false)
        setPrepareProgress(null)
      },
    })
  }

  const handleToggleFullscreen = async () => {
    const root = rootRef.current
    if (!root || typeof document === 'undefined') return
    try {
      if (document.fullscreenElement === root) {
        await document.exitFullscreen()
      } else {
        await root.requestFullscreen()
      }
    } catch {
      // Ignore browser fullscreen rejection.
    }
  }

  const handleSyncClipboard = async () => {
    if (typeof navigator === 'undefined' || !navigator.clipboard?.readText || !inputPipelineRef.current?.isInputReady()) {
      setClipboardFeedback(m.v15_desktop_clipboardUnavailable())
      return
    }
    try {
      const text = await navigator.clipboard.readText()
      if (!text) {
        setClipboardFeedback(m.v15_desktop_clipboardEmpty())
        return
      }
      const ok = pasteTextToRemote(text, false)
      setClipboardFeedback(
        ok ? m.v15_desktop_clipboardSynced() : m.v15_desktop_clipboardUnsupported(),
      )
    } catch {
      setClipboardFeedback(m.v15_desktop_clipboardDenied())
    }
  }

  const finishPreview = useEffectEvent((host: HTMLElement | null) => onPreview?.(host))
  useEffect(() => {
    if (!previewOnly) return
    const timeout = window.setTimeout(() => finishPreview(null), 10000)
    return () => window.clearTimeout(timeout)
  }, [previewOnly, botId, teamId])

  useEffect(() => {
    if (previewOnly && (effectiveStatus === 'error' || effectiveStatus === 'unavailable' || effectiveStatus === 'disconnected')) {
      finishPreview(null)
      return
    }
    if (!rfbTransport || connectionStatus !== 'connected' || frameReady) return
    // RFB connects before painting. Wait for the initial framebuffer update.
    const timer = window.setInterval(() => {
      const host = previewOnly ? previewHostRef.current : canvasHostRef.current
      const canvas = host?.querySelector('canvas')
      if (!canvas?.width || !canvas.height) return
      const context = canvas.getContext('2d')
      if (context?.getImageData(canvas.width / 2, canvas.height / 2, 1, 1).data[3]) {
        if (previewOnly) finishPreview(host)
        else setFrameReady(true)
      }
    }, 150)
    return () => window.clearInterval(timer)
  }, [previewOnly, effectiveStatus, rfbTransport, connectionStatus, frameReady])

  if (previewOnly) {
    return (
      <span
        ref={previewHostRef}
        aria-hidden="true"
        className="pointer-events-none invisible absolute h-11 w-[72px] overflow-hidden"
      >
        {isWebRtcTransport && (
          <video
            ref={videoRef}
            muted
            autoPlay
            playsInline
            onLoadedData={() => onPreview?.(previewHostRef.current)}
          />
        )}
      </span>
    )
  }

  const unavailableText = isWebRtcTransport && displayQuery.isError
    ? resolveApiErrorMessage(displayQuery.error, m.v15_desktop_loadInfoFailed())
    : (isWebRtcTransport ? displayInfo?.unavailable_reason : '')
      || statusMessage
      || m.v15_desktop_notRunning()

  const canPrepare = isWebRtcTransport && Boolean(displayInfo?.prepare_supported) && !isPreparing

  return (
    <div
      ref={rootRef}
      className={cn(
        'group/desktop relative flex h-full w-full flex-col overflow-hidden bg-page text-ink',
        className,
      )}
    >
      <div className="pointer-events-none absolute inset-x-0 top-2 z-10 flex items-center justify-center px-3 opacity-0 transition-opacity duration-150 group-hover/desktop:opacity-100 group-focus-within/desktop:opacity-100 [@media(hover:none)]:opacity-100">
        <div className="pointer-events-auto flex items-center gap-0.5 rounded-[var(--radius-md)] border border-line bg-raised/92 p-1 text-xs text-ink-3 backdrop-blur-xs">
          {clipboardFeedback ? (
            <span className="px-1.5">{clipboardFeedback}</span>
          ) : null}
          <IconButton
            label={m.v15_desktop_reconnectLabel()}
            size="xs"
            quiet
            onClick={handleReconnect}
          >
            <RefreshCw className="size-3.5" />
          </IconButton>
          {effectiveStatus === 'connected' ? (
            <IconButton
              label={m.v15_desktop_pasteClipboard()}
              size="xs"
              quiet
              onClick={() => void handleSyncClipboard()}
            >
              <ClipboardPaste className="size-3.5" />
            </IconButton>
          ) : null}
          <IconButton
            label={
              isFullscreen
                ? m.v15_desktop_exitFullscreen()
                : m.v15_desktop_fullscreen()
            }
            size="xs"
            quiet
            onClick={() => void handleToggleFullscreen()}
          >
            {isFullscreen ? (
              <Minimize2 className="size-3.5" />
            ) : (
              <Maximize2 className="size-3.5" />
            )}
          </IconButton>
        </div>
      </div>

      {/* Hidden editable target for local CJK IME & keyboard ownership across both transports. */}
      <textarea
        ref={keyboardRef}
        data-vnc-canvas="true"
        tabIndex={-1}
        aria-label={m.chat_display_keyboardInput()}
        autoComplete="off"
        autoCapitalize="off"
        spellCheck={false}
        style={keyboardPosition}
        className="sr-only"
        onKeyDown={handleRemoteKeyDown}
        onKeyUp={handleRemoteKeyUp}
        onCompositionStart={handleCompositionStart}
        onCompositionEnd={handleCompositionEnd}
        onInput={handleTextInput}
        onPaste={handleRemotePaste}
        onBlur={() => inputPipelineRef.current?.releaseKeyboard()}
      />

      {/* Main viewport */}
      {isDisplayReady ? (
        <div
          onContextMenu={isWebRtcTransport ? handleVideoContextMenu : undefined}
          className="relative h-full w-full min-h-0 flex-1 overflow-hidden"
        >
          {isWebRtcTransport ? (
            <video
              ref={videoRef}
              onLoadedData={() => setFrameReady(true)}
              data-vnc-canvas="true"
              tabIndex={0}
              autoPlay
              playsInline
              muted
              className="h-full w-full bg-page object-contain outline-none"
              onFocus={focusKeyboard}
              onMouseDown={handleVideoMouseDown}
              onMouseMove={handleVideoMouseMove}
              onMouseUp={handleVideoMouseUp}
              onMouseLeave={handleVideoMouseLeave}
              onWheel={handleVideoWheel}
              onKeyDown={handleRemoteKeyDown}
              onKeyUp={handleRemoteKeyUp}
              onPaste={handleRemotePaste}
              onBlur={() => inputPipelineRef.current?.releaseKeyboard()}
            />
          ) : (
            <div
              ref={canvasHostRef}
              data-novnc="true"
              data-vnc-canvas="true"
              onMouseDownCapture={handleRfbMouseDownCapture}
              onFocus={focusKeyboard}
              className="h-full w-full overflow-hidden [&>div]:h-full [&>div]:w-full"
            />
          )}

          {showStatsHud && isWebRtcTransport ? (
            <div
              aria-live="off"
              className="pointer-events-none absolute top-2 left-2 z-10 rounded-[var(--radius-md)] border border-card-border bg-raised/90 px-2.5 py-2 font-mono text-[11px] leading-relaxed text-ink-2 tabular-nums backdrop-blur-xs"
            >
              <div className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5">
                <span className="text-ink-3">{m.chat_display_stats_resolution()}</span>
                <span className="text-right text-ink">{webRtcStats?.resolution ?? '—'}</span>
                <span className="text-ink-3">{m.chat_display_stats_fps()}</span>
                <span className="text-right text-ink">
                  {webRtcStats?.fps !== null && webRtcStats?.fps !== undefined
                    ? `${webRtcStats.fps}`
                    : '—'}
                </span>
                <span className="text-ink-3">{m.chat_display_stats_bitrate()}</span>
                <span className="text-right text-ink">
                  {webRtcStats?.bitrateKbps !== null && webRtcStats?.bitrateKbps !== undefined
                    ? `${webRtcStats.bitrateKbps} kbps`
                    : '—'}
                </span>
                <span className="text-ink-3">{m.chat_display_stats_rtt()}</span>
                <span className="text-right text-ink">
                  {webRtcStats?.rttMs !== null && webRtcStats?.rttMs !== undefined
                    ? `${webRtcStats.rttMs} ms`
                    : '—'}
                </span>
                <span className="text-ink-3">{m.chat_display_stats_codec()}</span>
                <span className="text-right text-ink">{webRtcStats?.codec ?? '—'}</span>
              </div>
            </div>
          ) : null}

          {effectiveStatus !== 'connected' ? (
            <div className="absolute inset-0 flex flex-col items-center justify-center bg-page/85 px-6">
              {effectiveStatus === 'preparing'
                || effectiveStatus === 'loading'
                || effectiveStatus === 'connecting' ? (
                <DesktopLoadingState
                  status={effectiveStatus}
                  prepareProgress={prepareProgress}
                  connectStage={connectStage}
                  statusMessage={statusMessage}
                  m={m}
                />
              ) : (
                <PanePlaceholder
                  title={statusLabel(effectiveStatus, m)}
                  action={
                    <Button
                      size="sm"
                      variant="secondary"
                      leadingIcon={<RefreshCw className="size-3.5" />}
                      onClick={handleReconnect}
                    >
                      {m.v15_desktop_reconnect()}
                    </Button>
                  }
                >
                  {statusMessage || null}
                </PanePlaceholder>
              )}
            </div>
          ) : null}
        </div>
      ) : (
        <div className="flex h-full w-full flex-1 flex-col items-center justify-center px-6">
          {effectiveStatus === 'preparing' || effectiveStatus === 'loading' ? (
            <DesktopLoadingState
              status={effectiveStatus}
              prepareProgress={prepareProgress}
              connectStage={connectStage}
              statusMessage={statusMessage}
              m={m}
            />
          ) : (
            <PanePlaceholder
              title={statusLabel(effectiveStatus, m)}
              action={
                <div className="flex items-center justify-center gap-2">
                  {canPrepare ? (
                    <Button
                      size="sm"
                      variant="primary"
                      leadingIcon={<Play className="size-3.5" />}
                      onClick={handlePrepareDisplay}
                    >
                      {m.v15_desktop_startDisplay()}
                    </Button>
                  ) : null}
                  <Button
                    size="sm"
                    variant="secondary"
                    leadingIcon={<RefreshCw className="size-3.5" />}
                    onClick={handleReconnect}
                  >
                    {m.common_retry()}
                  </Button>
                </div>
              }
            >
              {unavailableText}
            </PanePlaceholder>
          )}
        </div>
      )}
    </div>
  )
}

export default DesktopEmbed
