import { Suspense, useState, type KeyboardEvent } from 'react'
import { basenameOfPath } from '@memohai/core/sidebar'
import {
  FolderOpen,
  GitBranch,
  Globe,
  Monitor,
  SquareTerminal,
} from 'lucide-react'
import { toast } from 'sonner'
import {
  InlineLoadingRow,
  SearchInput,
  ScrollArea,
  cn,
} from '@memohai/ui'
import {
  useBotQuery,
  useContainerFsListQuery,
  useCurrentTeamId,
  useFileComputer,
  useSubSessionsQuery,
} from '@/data'
import { lazyPanel } from '@/embeds/lazy-panel'
import { useMessages, type Messages } from '@/infra/i18n'
import {
  canManageBotPermissions,
  hasBotPermission,
  type BotPermission,
} from '../shared/permissions'

// The tree, its upload flow and the file-type icon font load with the files
// view rather than with every workspace panel.
const LazyWorkspaceFileTree = lazyPanel(() => import('./file-tree/WorkspaceFileTree'))

export interface FileTreeLauncherProps {
  readonly botId: string
  readonly teamId?: string
  readonly sessionId?: string
  readonly initialDir?: string
  readonly initialView?: 'launcher' | 'files'
  readonly canReadFiles?: boolean
  readonly canWriteFiles?: boolean
  readonly canExecTerminal?: boolean
  readonly canManageWorkspace?: boolean
  readonly onOpenTerminal: () => void
  readonly onOpenDesktop: () => void
  readonly onOpenBrowser: (address?: string) => void
  readonly onOpenFile: (path: string, title: string) => void
  readonly onFileRenamed?: (botId: string, computerId: string, oldPath: string, newPath: string) => void
  readonly onFileDeleted?: (botId: string, computerId: string, paths: readonly string[]) => void
  readonly onOpenSubSession: (sessionId: string, title: string) => void
  readonly className?: string
}

function allowsBotPermission(
  permissions: readonly string[] | null | undefined,
  permission: BotPermission,
): boolean {
  if (!permissions || permissions.length === 0) return true
  return hasBotPermission(permissions, permission)
}

function isImeEvent(event: KeyboardEvent<HTMLInputElement>): boolean {
  return (
    event.nativeEvent.isComposing
    || event.keyCode === 229
    || event.nativeEvent.keyCode === 229
  )
}

const LAUNCHER_ROW_CLASS =
  'flex w-full items-center gap-2.5 rounded-xl px-2.5 py-2 text-left outline-none hover:bg-hover-soft focus-visible:bg-hover-soft'

function formatSubSessionType(raw: string | undefined, m: Messages): string | null {
  switch (raw?.trim().toLowerCase()) {
    case 'subagent':
      return m.chat_sessionTypeSubagent()
    case 'schedule':
    case 'scheduled':
      return m.chat_sessionTypeSchedule()
    case 'acp':
    case 'acp_agent':
    case 'agent':
      return m.chat_sessionTypeACPAgent()
    case 'discuss':
      return m.chat_sessionTypeDiscuss()
    case 'chat':
      return m.chat_sessionTypeChat()
    default:
      return null
  }
}

function isBrowserAddress(raw: string): boolean {
  const trimmed = raw.trim()
  if (!trimmed) return false
  if (/^https?:\/\//i.test(trimmed)) return true
  if (/^localhost(:\d+)?(\/.*)?$/i.test(trimmed)) return true
  if (/^\d{1,3}(\.\d{1,3}){3}(:\d+)?(\/.*)?$/.test(trimmed)) return true
  if (/^\d{2,5}(\/.*)?$/.test(trimmed)) {
    const port = Number(trimmed.split('/')[0])
    return Number.isInteger(port) && port >= 1 && port <= 65535
  }
  if (/^[a-z0-9-]+(\.[a-z0-9-]+)+:\d+(\/.*)?$/i.test(trimmed)) return true
  return false
}

export function FileTreeLauncher(props: FileTreeLauncherProps) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = props.teamId ?? activeTeamId
  const [query, setQuery] = useState('')
  const [pickingFiles, setPickingFiles] = useState(props.initialView === 'files')
  const trimmed = query.trim()
  const browsing = pickingFiles || (Boolean(trimmed) && !isBrowserAddress(trimmed))
  const computer = useFileComputer(props.botId, teamId, browsing && props.canReadFiles !== false)

  // Keep the search input but retire selections and confirmations when the
  // same Bot starts serving a different filesystem.
  return (
    <FileTreeView
      key={computer.id}
      {...props}
      teamId={teamId}
      computer={computer}
      browsing={browsing}
      query={query}
      setQuery={setQuery}
      setPickingFiles={setPickingFiles}
    />
  )
}

interface FileTreeViewProps extends FileTreeLauncherProps {
  readonly teamId: string
  readonly computer: ReturnType<typeof useFileComputer>
  readonly browsing: boolean
  readonly query: string
  readonly setQuery: (query: string) => void
  readonly setPickingFiles: (value: boolean) => void
}


function FileTreeView({
  botId,
  teamId: effectiveTeamId,
  computer,
  browsing,
  query,
  setQuery,
  setPickingFiles,
  sessionId,
  initialDir = '/data',
  initialView = 'launcher',
  canReadFiles,
  canWriteFiles,
  canExecTerminal,
  canManageWorkspace,
  onOpenTerminal,
  onOpenDesktop,
  onOpenBrowser,
  onOpenFile,
  onFileRenamed,
  onFileDeleted,
  onOpenSubSession,
  className,
}: FileTreeViewProps) {
  const m = useMessages()
  const { id: computerId } = computer
  const locationReady = Boolean(computerId) && !computer.unavailable

  const needsBotPermissionsQuery =
    canReadFiles === undefined
    || canWriteFiles === undefined
    || canExecTerminal === undefined
    || canManageWorkspace === undefined
  const botQuery = useBotQuery(botId, {
    teamId: effectiveTeamId,
    enabled: needsBotPermissionsQuery,
  })
  const botPermissions = botQuery.data?.current_user_permissions
  const canRead = canReadFiles ?? allowsBotPermission(botPermissions, 'workspace_read')
  const canWrite = locationReady && (canWriteFiles ?? allowsBotPermission(botPermissions, 'workspace_write'))
  const canExec = canExecTerminal ?? allowsBotPermission(botPermissions, 'workspace_exec')
  const canManage = canManageWorkspace ?? canManageBotPermissions(botPermissions)

  const defaultRootDir = initialDir.trim() || '/data'
  const [rootDir, setRootDir] = useState(defaultRootDir)
  const trimmed = query.trim()
  const queryLower = trimmed.toLowerCase()
  const showingFiles = canRead && browsing

  // Shares the cache entry the tree lists its top level from.
  const rootQuery = useContainerFsListQuery(
    botId,
    { path: rootDir },
    { enabled: showingFiles && locationReady, teamId: effectiveTeamId, computerId },
  )
  const subSessionsQuery = useSubSessionsQuery(
    botId,
    sessionId ?? '',
    undefined,
    { enabled: Boolean(sessionId), teamId: effectiveTeamId },
  )
  const subSessions = subSessionsQuery.data?.items ?? []

  const rootEntries = locationReady && !rootQuery.isError ? rootQuery.data?.entries ?? [] : []
  const matchingEntries = queryLower
    ? rootEntries.filter((entry) =>
        entry.name.toLowerCase().includes(queryLower) || entry.path.toLowerCase().includes(queryLower))
    : rootEntries

  function handleSearchSubmit() {
    if (!trimmed) return
    if (isBrowserAddress(trimmed)) {
      if (!canManage) return
      onOpenBrowser(trimmed)
      setQuery('')
      return
    }
    if (!canRead || !locationReady) return
    if (matchingEntries.length > 0) {
      const first = matchingEntries.find(entry => entry.name === query || entry.path === query) ?? matchingEntries[0]!
      if (!first.addressable) {
        toast.error(m.bots_files_unsupportedNameHint())
        return
      }
      if (first.isDir) {
        setRootDir(first.path)
        setPickingFiles(true)
        setQuery('')
      } else {
        onOpenFile(first.path, first.name)
      }
      return
    }
    if (trimmed.startsWith('/')) {
      setPickingFiles(true)
      const base = basenameOfPath(trimmed)
      if (base.includes('.') && !trimmed.endsWith('/')) {
        onOpenFile(trimmed, base)
      } else {
        setRootDir(trimmed)
        setQuery('')
      }
    }
  }

  function handleSearchKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (isImeEvent(event)) return
    if (event.key === 'Enter') {
      event.preventDefault()
      handleSearchSubmit()
    } else if (event.key === 'Escape' && query) {
      event.preventDefault()
      setQuery('')
    }
  }

  const actions = [
    ...(canRead
      ? [
          {
            id: 'files',
            label: m.v15_workspace_openFiles(),
            Icon: FolderOpen,
            run: () => setPickingFiles(true),
          },
        ]
      : []),
    ...(canExec
      ? [
          {
            id: 'terminal',
            label: m.bots_tabs_terminal(),
            Icon: SquareTerminal,
            run: onOpenTerminal,
          },
        ]
      : []),
    ...(canManage
      ? [
          {
            id: 'browser',
            label: m.bots_desktop_browser(),
            Icon: Globe,
            run: () => onOpenBrowser(),
          },
          {
            id: 'desktop',
            label: m.bots_desktop_desktop(),
            Icon: Monitor,
            run: onOpenDesktop,
          },
        ]
      : []),
  ]

  return (
    <ScrollArea
      className={cn('h-full min-h-0 flex-1 bg-page', className)}
      viewportClassName="px-4 pt-5 pb-6"
    >
      {(canRead || canManage) && (
        <SearchInput
          autoFocus
          value={query}
          onValueChange={setQuery}
          onKeyDown={handleSearchKeyDown}
          onFocus={canRead ? LazyWorkspaceFileTree.preload : undefined}
          placeholder={canRead ? m.v15_workspace_searchFilesOrUrl() : m.v15_workspace_enterUrlOrPort()}
          spellCheck={false}
        />
      )}

      {showingFiles ? (
        <Suspense
          fallback={<InlineLoadingRow className="mt-4 px-2">{m.common_loading()}</InlineLoadingRow>}
        >
          <LazyWorkspaceFileTree
            botId={botId}
            teamId={effectiveTeamId}
            computer={computer}
            rootDir={rootDir}
            homeDir={defaultRootDir}
            onRootDirChange={setRootDir}
            query={trimmed}
            onBack={initialView !== 'files' && !trimmed ? () => setPickingFiles(false) : undefined}
            canWrite={canWrite}
            onOpenFile={onOpenFile}
            onFileRenamed={onFileRenamed}
            onFileDeleted={onFileDeleted}
          />
        </Suspense>
      ) : (
        <>
          {actions.length > 0 && (
            <div className={cn('space-y-0.5', (canRead || canManage) && 'mt-4')}>
              {actions.map(({ id, label, Icon, run }) => (
                <button
                  key={id}
                  type="button"
                  onClick={run}
                  onPointerEnter={id === 'files' ? LazyWorkspaceFileTree.preload : undefined}
                  className={LAUNCHER_ROW_CLASS}
                >
                  <Icon size={16} className="shrink-0 text-ink-2" aria-hidden="true" />
                  <span className="text-[14px] text-ink">{label}</span>
                </button>
              ))}
            </div>
          )}

          {sessionId && subSessions.length > 0 && (
            <div className="mt-6">
              <div className="mb-1.5 px-2.5 text-[12px] font-medium text-ink-3">
                {m.v15_workspace_subSessions()}
              </div>
              <div className="space-y-0.5">
                {subSessions.map((sub, index) => {
                  const subId = sub.id?.trim() ?? ''
                  const title = sub.title?.trim() || subId || m.v15_workspace_subSessions()
                  const subTypeLabel = formatSubSessionType(sub.type, m)
                  return (
                    <button
                      key={subId || index}
                      type="button"
                      disabled={!subId}
                      onClick={() => {
                        if (subId) onOpenSubSession(subId, title)
                      }}
                      className={LAUNCHER_ROW_CLASS}
                    >
                      <GitBranch
                        size={15}
                        className="shrink-0 text-ink-3"
                        aria-hidden="true"
                      />
                      <span className="min-w-0 flex-1 truncate text-[13.5px] text-ink">
                        {title}
                      </span>
                      {subTypeLabel && (
                        <span className="shrink-0 text-[12px] text-ink-3">
                          {subTypeLabel}
                        </span>
                      )}
                    </button>
                  )
                })}
              </div>
            </div>
          )}
        </>
      )}
    </ScrollArea>
  )
}
