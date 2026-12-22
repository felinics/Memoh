import {
  ActionCard,
  Badge,
  Button,
  Collapse,
  ConfirmPopover,
  DetailSubView,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  IconButton,
  InlineLoadingRow,
  Input,
  SecretInput,
  SegmentedControl,
  SegmentedItem,
  Select,
  SettingsRow,
  SettingsSection,
  Spinner,
  Switch,
  type SelectOption,
} from '@memohai/ui'
import {
  Check,
  CircleAlert,
  Globe,
  KeyRound,
  Pencil,
  RefreshCw,
  SlidersHorizontal,
  Terminal,
  Trash2,
} from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  UserFacingError,
  currentWorkspaceSessionKey,
  getPublicOrigin,
  sdkClient,
  useAuthorizeMcpOAuthMutation,
  useBotMcpOAuthStatusQuery,
  useCreateBotMcpMutation,
  useDeleteBotMcpMutation,
  useDiscoverMcpOAuthMutation,
  useProbeBotMcpMutation,
  useRevokeMcpOAuthTokenMutation,
  useUpdateBotMcpMutation,
  useWorkspaceSessionKey,
} from '@/data'
import {
  getBrowserHost,
  getLocationOrigin,
  navigatePopupWindow,
  openPopupWindow,
} from '@/infra/browser-host'
import { safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { type Messages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import {
  KeyValueEditor,
  pairsToRecord,
  recordToPairs,
  type KeyValuePair,
} from '@/shared/schema-field'
import { joinShellWords, splitShellWords } from './shell-words'
import {
  configArray,
  configMap,
  configValue,
  connectionFieldsChanged,
  draftEqual,
  extractCreatedMcpId,
  newDraftHasContent,
  parseMcpAuthorizeResult,
  parseMcpDiscoveryResult,
  parseMcpProbeResult,
  snapshotFromServer,
  type McpDraftState,
  type McpItem,
  type McpOAuthStatus,
  type McpToolDescriptor,
  type McpUpsertBody,
} from './types'

const DEFAULT_STDIO_COMMAND = 'npx -y @modelcontextprotocol/server-everything'
const MCP_OAUTH_PENDING_KEY = 'memoh:mcp-oauth-pending'
const OAUTH_POLL_INTERVAL_MS = 2_000
const OAUTH_POLL_TIMEOUT_MS = 120_000

interface ProbeErrorState {
  readonly message: string
  readonly raw?: unknown
}

export interface McpServerDetailViewProps {
  readonly botId: string
  readonly teamId?: string
  readonly server: McpItem | null
  readonly onBack: () => void
  readonly onCreated: (id: string) => void
  readonly onChanged: () => void
  readonly onDeleted: () => void
}

function pairsHaveContent(pairs: readonly KeyValuePair[]): boolean {
  return pairs.some((pair) => pair.key.trim() !== '' || pair.value.trim() !== '')
}

function buildUpsertBody(draft: McpDraftState, isActive: boolean, m: Messages): McpUpsertBody {
  const body: McpUpsertBody = {
    name: draft.name.trim() || m.mcp_unnamedServer(),
    is_active: isActive,
  }
  if (draft.connectionType === 'stdio') {
    body.command = draft.command.trim()
    if (draft.args.length > 0) body.args = draft.args
    if (Object.keys(draft.env).length > 0) body.env = draft.env
    if (draft.cwd.trim()) body.cwd = draft.cwd.trim()
  } else {
    body.url = draft.url.trim()
    if (Object.keys(draft.headers).length > 0) {
      body.headers = { ...draft.headers }
    }
    if (draft.transport === 'sse') {
      body.transport = 'sse'
    }
  }
  return body
}

function resolveMcpOAuthCallbackUrl(): string {
  const origin = (getPublicOrigin() || getLocationOrigin()).replace(/\/+$/, '')
  const rawBase = String(sdkClient.getConfig().baseUrl || '/api').trim()
  try {
    const base = new URL(rawBase, origin || 'http://localhost')
    base.pathname = `${base.pathname.replace(/\/+$/, '')}/oauth/mcp/callback`
    base.search = ''
    base.hash = ''
    return origin ? base.toString() : base.pathname
  } catch {
    const normalizedBase = rawBase.replace(/\/+$/, '')
    return origin
      ? `${origin}${normalizedBase.startsWith('/') ? normalizedBase : `/${normalizedBase}`}/oauth/mcp/callback`
      : '/api/oauth/mcp/callback'
  }
}

function resolveAllowedOAuthOrigins(expectedOrigin: string, callbackUrl: string): Set<string> {
  const allowedOrigins = new Set<string>()
  if (expectedOrigin) {
    allowedOrigins.add(expectedOrigin)
  }
  try {
    const callbackOrigin = new URL(callbackUrl, expectedOrigin || undefined).origin
    if (callbackOrigin && callbackOrigin !== 'null') {
      allowedOrigins.add(callbackOrigin)
    }
  } catch {
    // Ignore relative or unparseable callback URLs when no base origin is available.
  }
  return allowedOrigins
}

function buildInitialSeed(server: McpItem | null) {
  if (!server) {
    return {
      serverId: '',
      connectionType: 'stdio' as const,
      name: '',
      command: '',
      url: '',
      cwd: '',
      transport: 'http' as const,
      active: true,
      envPairs: [] as KeyValuePair[],
      headerPairs: [] as KeyValuePair[],
      status: 'unknown',
      statusError: null as ProbeErrorState | null,
      tools: [] as McpToolDescriptor[],
      savedSnapshot: null as McpDraftState | null,
    }
  }

  const cfg = server.config ?? {}
  const connectionType: 'stdio' | 'remote' = server.type === 'stdio' ? 'stdio' : 'remote'
  return {
    serverId: server.id,
    connectionType,
    name: server.name,
    command: joinShellWords(configValue(cfg, 'command'), configArray(cfg, 'args')),
    url: configValue(cfg, 'url'),
    cwd: configValue(cfg, 'cwd'),
    transport: (server.type === 'sse' ? 'sse' : 'http') as 'http' | 'sse',
    active: Boolean(server.is_active),
    envPairs: recordToPairs(configMap(cfg, 'env')) ?? [],
    headerPairs: recordToPairs(configMap(cfg, 'headers')) ?? [],
    status: server.status || 'unknown',
    statusError: server.status_message ? { message: server.status_message } : null,
    tools: server.tools_cache ?? [],
    savedSnapshot: snapshotFromServer(server, connectionType),
  }
}

export function McpServerDetailView({
  botId,
  teamId,
  server,
  onBack,
  onCreated,
  onChanged,
  onDeleted,
}: McpServerDetailViewProps) {
  const m = useMessages()
  const initial = buildInitialSeed(server)
  const [createdServerId, setCreatedServerId] = useState('')
  const serverId = initial.serverId || createdServerId

  const createMcp = useCreateBotMcpMutation()
  const updateMcp = useUpdateBotMcpMutation()
  const deleteMcp = useDeleteBotMcpMutation()
  const probeMcp = useProbeBotMcpMutation()
  const discoverOAuth = useDiscoverMcpOAuthMutation()
  const authorizeOAuth = useAuthorizeMcpOAuthMutation()
  const revokeOAuth = useRevokeMcpOAuthTokenMutation()

  const [connectionType, setConnectionType] = useState<'stdio' | 'remote'>(initial.connectionType)
  const [name, setName] = useState(initial.name)
  const [command, setCommand] = useState(initial.command)
  const [url, setUrl] = useState(initial.url)
  const [cwd, setCwd] = useState(initial.cwd)
  const [transport, setTransport] = useState<'http' | 'sse'>(initial.transport)
  const [active, setActive] = useState(initial.active)
  const [envPairs, setEnvPairs] = useState<KeyValuePair[]>(initial.envPairs)
  const [headerPairs, setHeaderPairs] = useState<KeyValuePair[]>(initial.headerPairs)
  const [envStash, setEnvStash] = useState<KeyValuePair[]>([])
  const [headerStash, setHeaderStash] = useState<KeyValuePair[]>([])
  const [savedSnapshot, setSavedSnapshot] = useState<McpDraftState | null>(initial.savedSnapshot)

  const [status, setStatus] = useState(initial.status)
  const [statusError, setStatusError] = useState<ProbeErrorState | null>(initial.statusError)
  const [tools, setTools] = useState<McpToolDescriptor[]>(initial.tools)
  const [sessionProbeResult, setSessionProbeResult] = useState<'ok' | 'error' | null>(null)
  const [probeAuthRequired, setProbeAuthRequired] = useState(false)

  const [saving, setSaving] = useState(false)
  const [activeSaving, setActiveSaving] = useState(false)
  const [probing, setProbing] = useState(false)
  const [deleting, setDeleting] = useState(false)
  const [showAdvanced, setShowAdvanced] = useState(false)

  const [nameEditing, setNameEditing] = useState(false)
  const [nameDraft, setNameDraft] = useState('')

  const [oauthDiscovering, setOauthDiscovering] = useState(false)
  const [oauthAuthorizing, setOauthAuthorizing] = useState(false)
  const [oauthRevoking, setOauthRevoking] = useState(false)
  const [oauthClientId, setOauthClientId] = useState('')
  const [oauthClientSecret, setOauthClientSecret] = useState('')
  const [oauthNeedsClientId, setOauthNeedsClientId] = useState(false)
  const [oauthDiscovered, setOauthDiscovered] = useState(false)

  const probeSeqRef = useRef(0)
  const mountedRef = useRef(true)
  const oauthCleanupRef = useRef<(() => void) | null>(null)
  const probeMutateAsync = probeMcp.mutateAsync

  const isSavedRemote =
    Boolean(serverId)
    && savedSnapshot?.connectionType === 'remote'
    && connectionType === 'remote'
  const scope = useWorkspaceSessionKey()
  const oauthStatusQuery = useBotMcpOAuthStatusQuery(botId, serverId, {
    enabled: isSavedRemote,
    teamId,
  })
  const oauthStatus: McpOAuthStatus | null = oauthStatusQuery.isError
    ? null
    : (oauthStatusQuery.data ?? null)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      probeSeqRef.current += 1
      oauthCleanupRef.current?.()
    }
  }, [])

  function captureDraft(): McpDraftState {
    const [parsedCommand, ...parsedArgs] = splitShellWords(command)
    const effectiveName = nameEditing ? nameDraft.trim() : name
    return {
      connectionType,
      name: effectiveName,
      command: parsedCommand ?? '',
      url,
      cwd,
      transport,
      args: parsedArgs,
      env: pairsToRecord(envPairs),
      headers: pairsToRecord(headerPairs),
    }
  }

  const currentDraft = captureDraft()
  const hasChanges = savedSnapshot
    ? !draftEqual(savedSnapshot, currentDraft)
    : newDraftHasContent(currentDraft) || pairsHaveContent(envStash) || pairsHaveContent(headerStash)

  const protocolOptions: SelectOption<'http' | 'sse'>[] = [
    { value: 'http', label: m.mcp_protocol_http() },
    { value: 'sse', label: m.mcp_protocol_sse() },
  ]

  const advancedHint =
    connectionType === 'stdio' ? m.mcp_advancedHintStdio() : m.mcp_advancedHintRemote()

  const oauthAuthorized = Boolean(oauthStatus?.has_token && !oauthStatus?.expired)
  const oauthRowDescription =
    oauthStatus?.has_token && oauthStatus.expired
      ? m.mcp_oauth_expired()
      : probeAuthRequired && !oauthStatus?.has_token
        ? m.mcp_oauth_signInRequired()
        : oauthNeedsClientId
          ? m.mcp_oauth_clientIdHint()
          : m.mcp_oauth_optionalHint()

  function handleTransportChange(next: 'stdio' | 'remote') {
    if (next === connectionType) return
    if (next === 'remote') {
      setEnvStash(envPairs)
      setEnvPairs([])
      if (headerPairs.length === 0 && headerStash.length > 0) {
        setHeaderPairs(headerStash)
      }
    } else {
      setHeaderStash(headerPairs)
      setHeaderPairs([])
      if (envPairs.length === 0 && envStash.length > 0) {
        setEnvPairs(envStash)
      }
    }
    setConnectionType(next)
  }

  function startNameEdit() {
    setNameDraft(name)
    setNameEditing(true)
  }

  function commitNameEdit() {
    if (!nameEditing) return
    setName(nameDraft.trim())
    setNameEditing(false)
  }

  function cancelNameEdit() {
    setNameEditing(false)
  }

  async function handleProbe(id: string) {
    if (!id) return
    const seq = ++probeSeqRef.current
    setProbing(true)
    setProbeAuthRequired(false)
    try {
      const raw = await probeMutateAsync({ botId, id, teamId })
      if (!mountedRef.current || probeSeqRef.current !== seq) return
      const data = parseMcpProbeResult(raw)
      if (data) {
        const nextStatus = data.status ?? status
        setStatus(nextStatus)
        setTools(data.tools ?? [])
        if (data.error) {
          setStatusError({ message: data.error, raw })
        } else {
          setStatusError(null)
        }
        setProbeAuthRequired(Boolean(data.auth_required))
        setSessionProbeResult(nextStatus === 'connected' ? 'ok' : 'error')
      }
      onChanged()
    } catch (error) {
      if (!mountedRef.current || probeSeqRef.current !== seq) return
      const view = formatLocalizedApiError(error, m.mcp_probeFailedNetwork())
      setStatus('error')
      setStatusError({ message: view.message, raw: error })
      setSessionProbeResult('error')
      onChanged()
    } finally {
      if (mountedRef.current && probeSeqRef.current === seq) {
        setProbing(false)
      }
    }
  }

  async function handleSave() {
    if (activeSaving) return
    if (nameEditing) {
      setName(nameDraft.trim())
      setNameEditing(false)
    }
    const wasNew = !serverId
    let draft = captureDraft()

    let usedDefaultCommand = false
    if (wasNew && draft.connectionType === 'stdio' && !draft.command.trim()) {
      const [defaultCmd, ...defaultArgs] = splitShellWords(DEFAULT_STDIO_COMMAND)
      draft = {
        ...draft,
        command: defaultCmd ?? '',
        args: defaultArgs,
      }
      usedDefaultCommand = true
    }

    const hasTarget =
      draft.connectionType === 'stdio' ? draft.command.trim() !== '' : draft.url.trim() !== ''
    if (!hasTarget) {
      toast.error(
        draft.connectionType === 'stdio' ? m.mcp_commandRequired() : m.mcp_urlRequired(),
      )
      return
    }

    setSaving(true)
    try {
      const needsProbe =
        !wasNew && savedSnapshot !== null && connectionFieldsChanged(savedSnapshot, draft)
      const body = buildUpsertBody(draft, active, m)

      if (wasNew) {
        const created = await createMcp.mutateAsync({ botId, teamId, body })
        if (!mountedRef.current) return
        const createdId = extractCreatedMcpId(created)
        toast.success(m.mcp_createSuccess())
        if (usedDefaultCommand) {
          setCommand(joinShellWords(draft.command, draft.args))
        }
        setSavedSnapshot(draft)
        if (createdId) {
          setCreatedServerId(createdId)
          onCreated(createdId)
          void handleProbe(createdId)
        } else {
          onChanged()
        }
      } else {
        await updateMcp.mutateAsync({ botId, id: serverId, teamId, body })
        if (!mountedRef.current) return
        toast.success(m.mcp_updateSuccess())
        setSavedSnapshot(draft)
        onChanged()
        if (needsProbe) {
          void handleProbe(serverId)
        }
      }
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.mcp_invalidConfig())
      }
    } finally {
      if (mountedRef.current) {
        setSaving(false)
      }
    }
  }

  async function handleToggleActive(nextActive: boolean) {
    if (!serverId) {
      setActive(nextActive)
      return
    }
    if (activeSaving || saving || !savedSnapshot) return

    const prev = active
    setActive(nextActive)
    setActiveSaving(true)
    try {
      await updateMcp.mutateAsync({
        botId,
        id: serverId,
        teamId,
        body: buildUpsertBody(savedSnapshot, nextActive, m),
      })
      onChanged()
    } catch (error) {
      setActive(prev)
      toastApiError(error, m.mcp_saveFailed())
    } finally {
      setActiveSaving(false)
    }
  }

  async function handleDelete() {
    if (!serverId) return
    setDeleting(true)
    try {
      await deleteMcp.mutateAsync({ botId, id: serverId, teamId })
      toast.success(m.mcp_deleteSuccess())
      onDeleted()
    } catch (error) {
      toastApiError(error, m.mcp_deleteFailed())
    } finally {
      setDeleting(false)
    }
  }

  async function runOAuthDiscover(): Promise<{ readonly ok: boolean; readonly needsClientId: boolean }> {
    if (!isSavedRemote) return { ok: false, needsClientId: false }
    setOauthDiscovering(true)
    setOauthNeedsClientId(false)
    try {
      const raw = await discoverOAuth.mutateAsync({ botId, id: serverId, teamId })
      if (!mountedRef.current) return { ok: false, needsClientId: false }
      const data = parseMcpDiscoveryResult(raw)
      const needsClientId = !data?.registration_endpoint
      if (needsClientId) {
        setOauthNeedsClientId(true)
      }
      return { ok: true, needsClientId }
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.mcp_oauth_discoverFailed())
      }
      return { ok: false, needsClientId: false }
    } finally {
      if (mountedRef.current) {
        setOauthDiscovering(false)
      }
    }
  }

  async function handleOAuthFlow() {
    if (!isSavedRemote || oauthDiscovering || oauthAuthorizing) return

    // Persist pending OAuth context BEFORE opening popup so the popup's cloned sessionStorage sees it immediately.
    safeSessionSet(MCP_OAUTH_PENDING_KEY, JSON.stringify({ botId, mcpId: serverId, teamId }))

    // Open placeholder popup synchronously on user click before async calls so browsers preserve user activation.
    const host = getBrowserHost()
    let popup: Window | null = null
    if (host.kind !== 'desktop') {
      popup = openPopupWindow({
        name: '_blank',
        width: 600,
        height: 700,
        loadingTitle: m.mcp_oauth_authorizing(),
        loadingMessage: m.mcp_oauth_authorizing(),
      })
      if (!popup) {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        toast.error(m.mcp_oauth_popupBlocked())
        return
      }
    }

    if (!oauthDiscovered) {
      const discovery = await runOAuthDiscover()
      if (!mountedRef.current || !discovery.ok || popup?.closed || currentWorkspaceSessionKey() !== scope) {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        popup?.close()
        return
      }
      setOauthDiscovered(true)
      if (discovery.needsClientId && !oauthClientId.trim()) {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        popup?.close()
        return
      }
    }

    setOauthAuthorizing(true)
    try {
      const callbackUrl = resolveMcpOAuthCallbackUrl()
      const raw = await authorizeOAuth.mutateAsync({
        botId,
        id: serverId,
        teamId,
        body: {
          client_id: oauthClientId.trim() || undefined,
          client_secret: oauthClientSecret.trim() || undefined,
          callback_url: callbackUrl,
        },
      })
      if (!mountedRef.current) {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        popup?.close()
        return
      }
      const data = parseMcpAuthorizeResult(raw)
      if (!data?.authorization_url) {
        throw new UserFacingError(m.mcp_oauth_flowInitFailed())
      }

      if (host.kind === 'desktop') {
        await host.openExternal(data.authorization_url)
        if (!mountedRef.current) {
          safeSessionRemove(MCP_OAUTH_PENDING_KEY)
          return
        }
      } else {
        if (!navigatePopupWindow(popup, data.authorization_url)) {
          safeSessionRemove(MCP_OAUTH_PENDING_KEY)
          popup?.close()
          toast.error(m.mcp_oauth_popupBlocked())
          setOauthAuthorizing(false)
          return
        }
      }

      const expectedOrigin = (getPublicOrigin() || getLocationOrigin()).replace(/\/+$/, '')
      const allowedOrigins = resolveAllowedOAuthOrigins(expectedOrigin, callbackUrl)
      let completed = false
      let pollTimer: ReturnType<typeof setTimeout>

      const cleanupListeners = () => {
        clearTimeout(pollTimer)
        clearTimeout(deadline)
        if (typeof window !== 'undefined') {
          window.removeEventListener('message', onMessage)
        }
        oauthCleanupRef.current = null
      }

      const finishOAuth = (
        result: 'success' | 'error',
        errorMessage?: string,
        cause?: unknown,
      ) => {
        if (completed) return
        completed = true
        cleanupListeners()
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        if (!mountedRef.current) return
        setOauthAuthorizing(false)
        if (currentWorkspaceSessionKey() !== scope) return
        if (result === 'success') {
          popup?.close()
          toast.success(m.mcp_oauth_authSuccess())
          void handleProbe(serverId)
        } else {
          const fallback = errorMessage || m.mcp_oauth_authFailed()
          toastApiError(cause ?? new UserFacingError(fallback), fallback)
        }
      }

      const onMessage = (event: MessageEvent) => {
        if (completed || !mountedRef.current) {
          cleanupListeners()
          return
        }
        if (!popup || event.source !== popup) return
        if (allowedOrigins.size > 0 && !allowedOrigins.has(event.origin)) return
        const payload = event.data as Record<string, unknown> | null
        if (!payload || typeof payload !== 'object') return

        if (payload.type === 'memoh:mcp-oauth-complete') {
          const msgBotId = typeof payload.botId === 'string' ? payload.botId : ''
          const msgMcpId = typeof payload.mcpId === 'string' ? payload.mcpId : ''
          if ((msgBotId && msgBotId !== botId) || (msgMcpId && msgMcpId !== serverId)) {
            return
          }
          if (typeof payload.ok !== 'boolean') return
        } else if (payload.type !== 'mcp-oauth-callback') {
          return
        }
        const ok = payload.type === 'memoh:mcp-oauth-complete' ? payload.ok : payload.status === 'success'
        const err = typeof payload.error === 'string' ? payload.error : undefined
        finishOAuth(ok ? 'success' : 'error', err, payload)
        if (ok && currentWorkspaceSessionKey() === scope) void oauthStatusQuery.refetch()
      }

      if (typeof window !== 'undefined') {
        window.addEventListener('message', onMessage)
      }

      oauthCleanupRef.current = () => {
        completed = true
        cleanupListeners()
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
      }

      // Refetching an active query cancels its previous read by default.
      // Wait for each result so slow connections can still complete, and
      // never interpret cached data from a failed refetch as an approval.
      const poll = async () => {
        const next = await oauthStatusQuery.refetch({ cancelRefetch: false })
        if (completed || !mountedRef.current) return
        if (currentWorkspaceSessionKey() !== scope) {
          finishOAuth('error')
        } else if (next.isSuccess && next.data?.has_token && !next.data.expired) {
          finishOAuth('success')
        } else if (popup?.closed) {
          finishOAuth('error', undefined, next.error)
        } else {
          pollTimer = setTimeout(poll, OAUTH_POLL_INTERVAL_MS)
        }
      }
      const deadline = setTimeout(() => finishOAuth('error'), OAUTH_POLL_TIMEOUT_MS)
      pollTimer = setTimeout(poll, OAUTH_POLL_INTERVAL_MS)
    } catch (error) {
      popup?.close()
      safeSessionRemove(MCP_OAUTH_PENDING_KEY)
      if (mountedRef.current) {
        toastApiError(error, m.mcp_oauth_flowInitFailed())
        setOauthAuthorizing(false)
      }
    }
  }

  async function handleOAuthRevoke() {
    if (!isSavedRemote || oauthRevoking) return
    setOauthRevoking(true)
    try {
      await revokeOAuth.mutateAsync({ botId, id: serverId, teamId })
      if (!mountedRef.current) return
      toast.success(m.mcp_oauth_revokeSuccess())
      setOauthDiscovered(false)
      setOauthNeedsClientId(false)
      setOauthClientId('')
      setOauthClientSecret('')
    } catch (error) {
      if (mountedRef.current) {
        toastApiError(error, m.mcp_oauth_revokeFailed())
      }
    } finally {
      if (mountedRef.current) {
        setOauthRevoking(false)
      }
    }
  }

  const probeButton = serverId ? (
    <Button
      type="button"
      variant="secondary"
      size="sm"
      disabled={hasChanges || saving || probing}
      leadingIcon={
        probing ? (
          <Spinner size="sm" />
        ) : sessionProbeResult === 'ok' ? (
          <Check size={14} strokeWidth={2} className="text-status-ok" aria-hidden="true" />
        ) : sessionProbeResult === 'error' ? (
          <CircleAlert size={14} strokeWidth={1.75} className="text-danger" aria-hidden="true" />
        ) : (
          <RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />
        )
      }
      onClick={() => {
        void handleProbe(serverId)
      }}
    >
      {m.mcp_probe()}
    </Button>
  ) : null

  const showProbeHoverError =
    Boolean(serverId) && sessionProbeResult === 'error' && Boolean(statusError?.message)

  return (
    <DetailSubView
      backLabel={m.bots_tabs_mcp()}
      onBack={onBack}
      dirty={hasChanges}
      unsavedTitle={m.common_unsaved()}
      unsavedDescription={m.mcp_unsavedChangesDesc()}
      unsavedConfirmLabel={m.mcp_discardAndSwitch()}
      unsavedCancelLabel={m.mcp_keepEditing()}
    >
      <div className="space-y-5">
        {serverId && (
          <SettingsSection>
            <div className="group/header flex flex-wrap items-center justify-between gap-x-3 gap-y-2 px-4 py-3 @[420px]/settings-card:flex-nowrap">
              <div className="flex min-w-[140px] flex-1 items-center gap-3">
                <span className="flex size-9 shrink-0 items-center justify-center rounded-full bg-rail text-ink-2">
                  {connectionType === 'stdio' ? (
                    <Terminal size={16} strokeWidth={1.75} aria-hidden="true" />
                  ) : (
                    <Globe size={16} strokeWidth={1.75} aria-hidden="true" />
                  )}
                </span>

                <div className="min-w-0 flex-1">
                  <div className="flex h-8 items-center gap-1.5">
                    {nameEditing ? (
                      <Input
                        size="sm"
                        autoFocus
                        value={nameDraft}
                        aria-label={m.common_name()}
                        className="max-w-[20rem]"
                        onChange={(event) => setNameDraft(event.target.value)}
                        onKeyDown={(event) => {
                          if (event.nativeEvent.isComposing || event.keyCode === 229) return
                          if (event.key === 'Enter') commitNameEdit()
                          if (event.key === 'Escape') cancelNameEdit()
                        }}
                        onBlur={commitNameEdit}
                      />
                    ) : (
                      <>
                        <span className="truncate text-[14px] font-medium text-ink">
                          {name || m.mcp_unnamedServer()}
                        </span>
                        <IconButton
                          label={m.common_edit()}
                          size="xs"
                          quiet
                          className="opacity-0 transition-opacity group-hover/header:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100"
                          onClick={startNameEdit}
                        >
                          <Pencil size={13} strokeWidth={1.7} aria-hidden="true" />
                        </IconButton>
                      </>
                    )}
                  </div>
                </div>
              </div>

              <div className="ml-auto flex shrink-0 flex-wrap items-center gap-2">
                {status === 'connected' && (
                  <Badge variant="ok" size="sm">
                    {m.mcp_statusConnected()}
                  </Badge>
                )}
                {status === 'error' && (
                  <Badge variant="danger" size="sm">
                    {m.mcp_statusError()}
                  </Badge>
                )}
                <ConfirmPopover
                  title={m.mcp_deleteConfirm()}
                  cancelLabel={m.common_cancel()}
                  confirmLabel={m.common_delete()}
                  destructive
                  loading={deleting}
                  onConfirm={handleDelete}
                  trigger={
                    <IconButton
                      label={m.common_delete()}
                      size="sm"
                      quiet
                      className="text-ink-3 hover:text-danger"
                    >
                      <Trash2 size={15} strokeWidth={1.7} aria-hidden="true" />
                    </IconButton>
                  }
                />
                <Switch
                  checked={active}
                  disabled={saving || activeSaving}
                  aria-label={m.common_enabled()}
                  onCheckedChange={(checked) => {
                    void handleToggleActive(checked)
                  }}
                />
              </div>
            </div>
          </SettingsSection>
        )}

        <SettingsSection
          footer={
            <>
              {serverId && hasChanges && (
                <span className="mr-auto text-[12px] text-ink-3">{m.common_unsaved()}</span>
              )}
              {probeButton &&
                (showProbeHoverError ? (
                  <HoverCard>
                    <HoverCardTrigger delay={120} render={<span className="inline-flex">{probeButton}</span>} />
                    <HoverCardContent
                      side="top"
                      width="w-80 max-w-[calc(100vw-2rem)]"
                      className="max-h-44 overflow-auto text-[12.5px] break-words whitespace-pre-wrap text-danger"
                    >
                      <p>{statusError?.message}</p>
                      {statusError?.raw !== undefined && (
                        <ErrorCorrelation error={statusError.raw} compact className="mt-1.5" />
                      )}
                    </HoverCardContent>
                  </HoverCard>
                ) : (
                  probeButton
                ))}
              <Button
                variant="primary"
                size="sm"
                disabled={probing || activeSaving || (Boolean(serverId) && !hasChanges)}
                loading={saving}
                onClick={() => {
                  void handleSave()
                }}
              >
                {serverId ? m.common_save() : m.mcp_createServer()}
              </Button>
            </>
          }
        >
          <div className="px-4 py-4">
            <FormStack gap="card">
              {!serverId && (
                <FieldStack label={m.common_name()} htmlFor="mcp-field-name">
                  <Input
                    id="mcp-field-name"
                    value={name}
                    placeholder={m.mcp_placeholders_name()}
                    onChange={(event) => setName(event.target.value)}
                  />
                </FieldStack>
              )}

              <FieldStack label={m.mcp_transportType()}>
                <SegmentedControl label={m.mcp_transportType()} className="w-fit">
                  <SegmentedItem
                    active={connectionType === 'stdio'}
                    onClick={() => handleTransportChange('stdio')}
                  >
                    {m.mcp_types_stdio()}
                  </SegmentedItem>
                  <SegmentedItem
                    active={connectionType === 'remote'}
                    onClick={() => handleTransportChange('remote')}
                  >
                    {m.mcp_types_remote()}
                  </SegmentedItem>
                </SegmentedControl>
              </FieldStack>

              {connectionType === 'stdio' ? (
                <>
                  <FieldStack label={m.mcp_command()} htmlFor="mcp-field-command">
                    <Input
                      id="mcp-field-command"
                      value={command}
                      className="font-mono"
                      placeholder={m.mcp_commandPlaceholder()}
                      onChange={(event) => setCommand(event.target.value)}
                    />
                  </FieldStack>
                  <FieldStack
                    label={m.mcp_cwd()}
                    labelTrailing={
                      <span className="text-[12px] text-ink-3">{m.common_optional()}</span>
                    }
                    htmlFor="mcp-field-cwd"
                  >
                    <Input
                      id="mcp-field-cwd"
                      value={cwd}
                      className="font-mono"
                      placeholder={m.mcp_cwdPlaceholder()}
                      onChange={(event) => setCwd(event.target.value)}
                    />
                  </FieldStack>
                </>
              ) : (
                <>
                  <FieldStack label={m.mcp_endpointUrl()} htmlFor="mcp-field-url">
                    <Input
                      id="mcp-field-url"
                      type="url"
                      value={url}
                      className="font-mono"
                      placeholder={m.mcp_placeholders_url()}
                      onChange={(event) => setUrl(event.target.value)}
                    />
                  </FieldStack>
                  <FieldStack label={m.mcp_streamProtocol()}>
                    <Select<'http' | 'sse'>
                      variant="field"
                      label={m.mcp_streamProtocol()}
                      value={transport}
                      options={protocolOptions}
                      onValueChange={setTransport}
                    />
                  </FieldStack>
                </>
              )}
            </FormStack>
          </div>
        </SettingsSection>

        <ActionCard
          title={m.mcp_advancedSettings()}
          description={advancedHint}
          icon={<SlidersHorizontal size={16} strokeWidth={1.75} aria-hidden="true" />}
          onClick={() => setShowAdvanced(true)}
        />

        {isSavedRemote && (
          <SettingsSection title={m.mcp_oauth_title()}>
            {oauthStatusQuery.isLoading && !oauthStatus ? (
              <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
            ) : oauthStatusQuery.isError && !oauthAuthorizing ? (
              <SettingsRow
                first
                stack="sm"
                label={m.mcp_oauth_signInLabel()}
                description={m.provider_oauth_statusLoadFailed()}
              >
                <Button
                  type="button"
                  size="sm"
                  variant="secondary"
                  loading={oauthStatusQuery.isFetching}
                  onClick={() => void oauthStatusQuery.refetch()}
                >
                  {m.common_retry()}
                </Button>
              </SettingsRow>
            ) : oauthAuthorized ? (
              <SettingsRow
                first
                stack="sm"
                label={m.mcp_oauth_signInLabel()}
                description={m.mcp_oauth_authorized()}
              >
                <ConfirmPopover
                  title={m.mcp_oauth_revoke()}
                  description={m.mcp_oauth_revokeConfirm()}
                  cancelLabel={m.common_cancel()}
                  confirmLabel={m.mcp_oauth_revoke()}
                  destructive
                  loading={oauthRevoking}
                  onConfirm={handleOAuthRevoke}
                  trigger={
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="w-full shrink-0 text-ink-3 @[420px]/settings-card:w-auto"
                    >
                      {m.mcp_oauth_revoke()}
                    </Button>
                  }
                />
              </SettingsRow>
            ) : (
              <>
                <SettingsRow
                  first
                  stack="sm"
                  label={m.mcp_oauth_signInLabel()}
                  description={oauthRowDescription}
                >
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    className="w-full shrink-0 @[420px]/settings-card:w-auto"
                    loading={oauthDiscovering || oauthAuthorizing}
                    disabled={oauthDiscovering || oauthAuthorizing}
                    leadingIcon={<KeyRound size={14} strokeWidth={1.75} aria-hidden="true" />}
                    onClick={() => {
                      void handleOAuthFlow()
                    }}
                  >
                    {oauthDiscovering
                      ? m.mcp_oauth_discovering()
                      : oauthAuthorizing
                        ? m.mcp_oauth_authorizing()
                        : m.mcp_oauth_authorize()}
                  </Button>
                </SettingsRow>

                <Collapse open={oauthNeedsClientId}>
                  <div className="border-t border-line px-4 py-4">
                    <FormStack gap="card">
                      <FieldStack label={m.mcp_oauth_clientId()} htmlFor="mcp-oauth-client-id">
                        <Input
                          id="mcp-oauth-client-id"
                          value={oauthClientId}
                          className="font-mono"
                          autoComplete="off"
                          placeholder={m.mcp_oauth_clientIdPlaceholder()}
                          onChange={(event) => setOauthClientId(event.target.value)}
                        />
                      </FieldStack>
                      <FieldStack
                        label={m.mcp_oauth_clientSecret()}
                        htmlFor="mcp-oauth-client-secret"
                      >
                        <SecretInput
                          id="mcp-oauth-client-secret"
                          value={oauthClientSecret}
                          className="font-mono"
                          placeholder={m.mcp_oauth_clientSecretPlaceholder()}
                          aria-label={m.mcp_oauth_clientSecret()}
                          onChange={setOauthClientSecret}
                        />
                      </FieldStack>
                    </FormStack>
                  </div>
                </Collapse>
              </>
            )}
          </SettingsSection>
        )}

        <Dialog open={showAdvanced} onOpenChange={setShowAdvanced}>
          <DialogContent size="lg" showClose>
            <DialogHeader>
              <DialogTitle>{m.mcp_advancedSettings()}</DialogTitle>
            </DialogHeader>
            <DialogBody>
              {connectionType === 'stdio' ? (
                <FieldStack label={m.mcp_envVars()}>
                  <KeyValueEditor
                    value={envPairs}
                    onChange={setEnvPairs}
                    keyPlaceholder={m.mcp_placeholders_envKey()}
                    valuePlaceholder={m.mcp_placeholders_envValue()}
                  />
                </FieldStack>
              ) : (
                <FieldStack label={m.mcp_httpHeaders()}>
                  <KeyValueEditor
                    value={headerPairs}
                    onChange={setHeaderPairs}
                    keyPlaceholder={m.mcp_placeholders_headerKey()}
                    valuePlaceholder={m.mcp_placeholders_headerValue()}
                  />
                </FieldStack>
              )}
            </DialogBody>
          </DialogContent>
        </Dialog>

        {serverId && status === 'connected' && (
          <SettingsSection title={m.mcp_discoveredTools()}>
            <div className="px-4 py-3.5">
              {tools.length === 0 ? (
                <p className="text-[13px] text-ink-3">{m.mcp_noToolsExposed()}</p>
              ) : (
                <div className="flex flex-wrap gap-1.5">
                  {tools.map((tool, index) => (
                    <Badge
                      key={tool.name || `tool-${index}`}
                      variant="surface"
                      size="sm"
                      className="max-w-full truncate font-mono"
                      title={tool.description}
                    >
                      {tool.name}
                    </Badge>
                  ))}
                </div>
              )}
            </div>
          </SettingsSection>
        )}
      </div>
    </DetailSubView>
  )
}
