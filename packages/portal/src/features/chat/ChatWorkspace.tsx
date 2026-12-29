import {
  createClient,
  EnvironmentAvailability,
  WorkspaceLifecycle,
  WorkspaceService,
  type Workspace,
} from '@memoh/api-sdk';
import { Button, CursorPagination, Dialog, DialogBody, DialogFooter, Input, Spinner } from '@memoh/ui';
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query';
import { ChevronUp, Folder, FolderOpen, RefreshCw } from 'lucide-react';
import { useMemo, useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport } from '#shared/api/transport';
import { usePortalAccess, useWorkspaceSession } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { currentTenant, readForTenant, type ChatSession } from './chatHistory';
import type { ChatWorkspace } from './chatTurn';

export const workspaceClient = createClient(WorkspaceService, portalTransport);

type Choice = ChatWorkspace & { scope: string; pageToken: string; confirmed: boolean };

export interface WorkspaceSwitchAction {
  workspaceId?: string;
  workingDirectory?: string;
  clearWorkspace?: boolean;
}

export interface BoundWorkspaceOptions {
  boundWorkspace?: { workspaceId: string; workingDirectory: string };
  disabled?: boolean;
  onApplyWorkspace?: (action: WorkspaceSwitchAction) => void;
}

function isRegistered(item: Workspace) {
  return item.lifecycle === WorkspaceLifecycle.REGISTERED;
}

function RemoteDirectoryBrowser({
  session,
  workspace,
  currentPath,
  onSelectPath,
}: {
  session: ChatSession;
  workspace: Workspace;
  currentPath: string;
  onSelectPath: (path: string) => void;
}) {
  const m = useMessages();
  const [filter, setFilter] = useState('');
  const online = workspace.environment?.availability === EnvironmentAvailability.ONLINE;
  const hasFiles = !!workspace.environment?.files;
  const browsePath = currentPath.trim() || '.';
  const browse = useQuery({
    queryKey: [
      ...portalQueryKeys.currentTenant(session.tenantId),
      'workspaceBrowse',
      session.userId,
      workspace.id,
      browsePath,
    ],
    queryFn:
      online && hasFiles
        ? ({ signal }) =>
            readForTenant(session, signal, (options) =>
              workspaceClient.browseDirectory({ workspaceId: workspace.id, path: browsePath }, options),
            )
        : skipToken,
    gcTime: 0,
    retry: false,
  });

  const entries = useMemo(() => {
    const list = browse.data?.entries ?? [];
    const q = filter.trim().toLowerCase();
    if (!q) return list;
    return list.filter((entry) => entry.name.toLowerCase().includes(q));
  }, [browse.data?.entries, filter]);

  if (!online) {
    return <p className="text-xs text-ink-3">{m.chat_workspace_browseOffline()}</p>;
  }
  if (!hasFiles) {
    return <p className="text-xs text-ink-3">{m.chat_workspace_browseNoFiles()}</p>;
  }

  return (
    <div className="space-y-1.5 rounded-panel border border-line bg-surface-muted p-2">
      <div className="flex items-center justify-between gap-2 text-xs text-ink-2">
        <span className="min-w-0 flex-1 truncate font-mono" dir="ltr" title={browse.data?.resolvedPath || browsePath}>
          {browse.data?.resolvedPath || browsePath}
        </span>
        <div className="flex shrink-0 items-center gap-1">
          {browse.data?.parentPath && (
            <Button
              type="button"
              size="xs"
              variant="ghost"
              disabled={browse.isFetching}
              onClick={() => {
                setFilter('');
                onSelectPath(browse.data.parentPath);
              }}
            >
              <ChevronUp size={13} aria-hidden="true" />
              ..
            </Button>
          )}
          <Button
            type="button"
            size="xs"
            variant="ghost"
            aria-label={m.common_refresh()}
            disabled={browse.isFetching}
            onClick={() => void browse.refetch()}
          >
            <RefreshCw size={12} aria-hidden="true" />
          </Button>
        </div>
      </div>
      <Input
        className="h-8 text-xs"
        value={filter}
        placeholder={m.chat_workspace_filterPlaceholder()}
        onChange={(event) => setFilter(event.target.value)}
      />
      <div className="scroll-thin max-h-40 space-y-0.5 overflow-y-auto rounded-control border border-line bg-page p-1">
        {browse.isPending ? (
          <div className="p-2">
            <Spinner size="sm" label={m.common_loading()} />
          </div>
        ) : browse.isError ? (
          <QueryErrorState
            compact
            error={browse.error}
            onRetry={() => void browse.refetch()}
            retrying={browse.isFetching}
          />
        ) : entries.length === 0 ? (
          <p className="px-2 py-1.5 text-xs text-ink-3">
            {filter.trim() ? m.chat_workspace_noMatchingDirs() : m.chat_workspace_noSubdirs()}
          </p>
        ) : (
          entries.map((entry) => (
            <button
              key={entry.path}
              type="button"
              className="flex w-full cursor-pointer items-center gap-2 rounded-control px-2 py-1 text-left text-xs text-ink hover:bg-hover"
              onClick={() => {
                setFilter('');
                onSelectPath(entry.path);
              }}
            >
              <Folder size={13} className="shrink-0 text-ink-3" aria-hidden="true" />
              <span className="min-w-0 flex-1 truncate font-mono" dir="ltr">
                {entry.name}
              </span>
            </button>
          ))
        )}
      </div>
      {browse.data?.truncated && <p className="text-[11px] text-ink-3">{m.chat_workspace_browseTruncated()}</p>}
    </div>
  );
}

export function useChatWorkspace(session: ChatSession, enabled: boolean, options?: BoundWorkspaceOptions) {
  const m = useMessages();
  const client = useQueryClient();
  const access = usePortalAccess();
  const { allowed, current, userId } = useWorkspaceSession(access);
  const isExistingSession = !!options?.onApplyWorkspace;
  const boundWorkspace = options?.boundWorkspace;
  const switchDisabled = !!options?.disabled;
  const scope =
    enabled && allowed && userId === session.userId && access.activeTenantId === session.tenantId
      ? [session.tenantId, userId, session.conversationId].join(':')
      : null;
  const [choice, setChoice] = useState<Choice | null>(null);
  const tenantKey = portalQueryKeys.currentTenant(session.tenantId);
  const pageToken = choice?.pageToken;
  const queryKey = [...tenantKey, 'chatWorkspaces', scope, pageToken];
  const list = useQuery({
    queryKey,
    queryFn:
      scope && choice?.scope === scope
        ? ({ signal }) =>
            readForTenant(session, signal, (options) =>
              workspaceClient.listWorkspaces({ pageToken, pageSize: 20 }, options),
            )
        : skipToken,
    gcTime: 0,
  });
  const items = list.data?.items ?? [];
  const selected = items.find((item) => item.id === choice?.workspaceId && isRegistered(item));
  function connectionLabel(item: Workspace) {
    if (item.environment?.availability === EnvironmentAvailability.ONLINE) return m.workspace_live();
    if (item.environment?.availability === EnvironmentAvailability.OFFLINE) return m.workspace_offline();
    return m.chat_workspace_connectionUnknown();
  }
  // A draft can change identity without remounting the editor. Do not carry its binding across.
  if (choice && choice.scope !== scope) {
    setChoice(null);
  } else if (!isExistingSession && choice?.workspaceId && (!selected || list.isError || list.isPlaceholderData)) {
    if (choice.confirmed) setChoice(null);
    else openPage(choice.pageToken);
  }
  const idle =
    list.isSuccess && !list.isPlaceholderData && list.fetchStatus === 'idle' && current.fetchStatus === 'idle';
  function matches(key: readonly unknown[], data: unknown) {
    const state = client.getQueryState(key);
    return state?.status === 'success' && state.fetchStatus === 'idle' && !state.isInvalidated && state.data === data;
  }
  function canBind() {
    return currentTenant(session) && matches(tenantKey, current.data) && matches(queryKey, list.data);
  }
  function openPage(pageToken: string, initial?: { workspaceId: string; workingDirectory: string }) {
    if (scope) {
      setChoice({
        scope,
        pageToken,
        workspaceId: initial?.workspaceId ?? '',
        workingDirectory: initial?.workingDirectory || '.',
        confirmed: false,
      });
    }
  }
  function clear() {
    setChoice(null);
  }

  const directory = choice?.workingDirectory ?? '';
  const valid = !!directory.trim() && !directory.includes('\0') && new TextEncoder().encode(directory).length <= 4096;
  const binding = choice?.confirmed && selected ? { workspaceId: selected.id, workingDirectory: directory } : undefined;
  const ready = isExistingSession ? true : !choice || (!!binding && idle);
  let control = null;
  if (scope && !choice) {
    if (isExistingSession && boundWorkspace?.workspaceId) {
      control = (
        <div className="flex flex-wrap items-center gap-2 px-2 text-[13px] text-ink-2">
          <FolderOpen size={14} className="shrink-0" aria-hidden="true" />
          <span className="min-w-0 [overflow-wrap:anywhere]">
            {m.chat_workspace_bound({ name: boundWorkspace.workspaceId })}{' '}
            <code dir="ltr" className="whitespace-pre-wrap">
              {boundWorkspace.workingDirectory || '.'}
            </code>
          </span>
          <Button
            type="button"
            size="xs"
            variant="ghost"
            disabled={switchDisabled}
            onClick={() => openPage('', boundWorkspace)}
          >
            {m.chat_workspace_change()}
          </Button>
        </div>
      );
    } else {
      control = (
        <Button
          type="button"
          size="xs"
          variant="ghost"
          className="self-start"
          disabled={switchDisabled}
          onClick={() => openPage('')}
        >
          <FolderOpen size={14} aria-hidden="true" />
          {isExistingSession ? m.chat_control_workspace() : m.chat_workspace_choose()}
        </Button>
      );
    }
  } else if (!isExistingSession && binding && selected) {
    control = (
      <div className="flex items-center gap-2 px-2 text-[13px] text-ink-2">
        <FolderOpen size={14} className="shrink-0" aria-hidden="true" />
        <span className="min-w-0 [overflow-wrap:anywhere]">
          {m.chat_workspace_bound({ name: selected.name })}{' '}
          <code dir="ltr" className="whitespace-pre-wrap">
            {directory}
          </code>
          <span className="block text-xs text-ink-3">{connectionLabel(selected)}</span>
        </span>
        <Button type="button" size="xs" variant="ghost" onClick={clear}>
          {m.common_clear()}
        </Button>
      </div>
    );
  } else if (choice) {
    control = (
      <Dialog
        open
        title={m.chat_workspace_choose()}
        description={isExistingSession ? m.chat_workspace_switchHint() : m.chat_workspace_access()}
        onOpenChange={(open) => !open && clear()}
      >
        <DialogBody>
          {list.isError ? (
            <QueryErrorState
              compact
              error={list.error}
              onRetry={() => void list.refetch()}
              retrying={list.isFetching}
              onResetPage={() => openPage('')}
            />
          ) : list.isPending || list.isPlaceholderData ? (
            <Spinner label={m.common_loading()} />
          ) : (
            <>
              <div className="scroll-thin max-h-48 space-y-1 overflow-y-auto">
                {!items.some(isRegistered) && <p className="text-sm text-ink-2">{m.chat_workspace_empty()}</p>}
                {items.map((item) =>
                  isRegistered(item) ? (
                    <label
                      key={item.id}
                      className="flex cursor-pointer items-center gap-2 rounded-control px-2 py-1 hover:bg-hover has-checked:bg-hover"
                    >
                      <input
                        type="radio"
                        name="workspace"
                        checked={choice.workspaceId === item.id}
                        disabled={!idle}
                        onChange={() =>
                          setChoice({
                            ...choice,
                            workspaceId: item.id,
                            workingDirectory:
                              item.id === boundWorkspace?.workspaceId ? boundWorkspace.workingDirectory || '.' : '.',
                          })
                        }
                      />
                      <span className="min-w-0 text-sm break-all">
                        {item.name}
                        <span className="block text-xs text-ink-2">{connectionLabel(item)}</span>
                        <span className="block text-xs text-ink-3">{item.id}</span>
                      </span>
                    </label>
                  ) : (
                    <div key={item.id} className="px-2 py-1 text-sm break-all text-ink-3">
                      {item.name}
                      <span className="block text-xs">{m.workspace_disabled()}</span>
                    </div>
                  ),
                )}
              </div>
              <CursorPagination
                prevPageToken={list.data.prevPageToken}
                nextPageToken={list.data.nextPageToken}
                prevLabel={m.common_prev()}
                nextLabel={m.common_next()}
                loading={list.isFetching}
                onNavigate={(token) => openPage(token)}
              />
              {selected && (
                <div className="space-y-2 pt-2">
                  <label className="block space-y-1 text-sm">
                    {m.chat_workspace_directory()}
                    <Input
                      autoComplete="off"
                      spellCheck={false}
                      dir="ltr"
                      value={directory}
                      aria-invalid={!valid}
                      onChange={(event) => setChoice({ ...choice, workingDirectory: event.target.value })}
                    />
                    {!valid && (
                      <span role="alert" className="text-xs text-danger">
                        {m.chat_workspace_invalidDirectory()}
                      </span>
                    )}
                  </label>
                  <RemoteDirectoryBrowser
                    session={session}
                    workspace={selected}
                    currentPath={directory}
                    onSelectPath={(path) => setChoice({ ...choice, workingDirectory: path })}
                  />
                </div>
              )}
            </>
          )}
        </DialogBody>
        <DialogFooter>
          {isExistingSession && boundWorkspace?.workspaceId && (
            <Button
              type="button"
              variant="ghost"
              className="mr-auto text-danger"
              onClick={() => {
                options?.onApplyWorkspace?.({ clearWorkspace: true });
                clear();
              }}
            >
              {m.chat_workspace_unbind()}
            </Button>
          )}
          <Button variant="ghost" onClick={clear}>
            {m.common_cancel()}
          </Button>
          <Button
            variant="primary"
            disabled={!selected || !idle || !valid}
            onClick={() => {
              if (!canBind() || !selected) return;
              if (isExistingSession) {
                options?.onApplyWorkspace?.({ workspaceId: selected.id, workingDirectory: directory });
                clear();
              } else {
                setChoice({ ...choice, confirmed: true });
              }
            }}
          >
            {m.chat_workspace_confirm()}
          </Button>
        </DialogFooter>
      </Dialog>
    );
  }
  return { control, binding, ready, canSubmit: () => isExistingSession || !choice || (ready && canBind()) };
}
