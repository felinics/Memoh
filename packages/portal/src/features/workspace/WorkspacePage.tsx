import {
  isInvalidPageTokenError,
  parseApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  type ListWorkspacesResponse,
  type Workspace,
} from '@memoh/api-sdk';
import { Badge, Button, CursorPagination, Spinner } from '@memoh/ui';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Suspense, useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { useTenantStore } from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner, type InlineRefreshErrorBannerProps } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { lazyPanel } from '#shared/ui/lazyPanel';
import { ConnectDeviceDialog } from './ConnectDeviceDialog';
import { ExecutionHistory } from './ExecutionHistory';
import { WorkspaceDetail } from './WorkspaceDetail';
import { workspaceConnectionState } from './helpers';
import {
  accessLost,
  isCurrent,
  options,
  rejectWorkspaceRead,
  workspaceClient,
  type Attachment,
  type SessionIdentity,
} from './pty';

const TerminalPanel = lazyPanel(() => import('./TerminalPanel').then((mod) => ({ default: mod.TerminalPanel })));

function unavailable(workspace: Workspace, m: PortalMessages) {
  const env = workspace.environment;
  if (workspace.lifecycle !== WorkspaceLifecycle.REGISTERED) return m.workspace_disabled();
  const connection = workspaceConnectionState(workspace);
  if (connection === 'offline') return m.workspace_offline();
  if (connection === 'unknown') return m.workspace_status_unknown();
  if (!env?.process || !env.processInspection || !env.pty) return m.workspace_unsupported();
  return null;
}

type WorkspacePageProps = SessionIdentity & {
  canManageTenant?: boolean;
  accessError?: InlineRefreshErrorBannerProps | null;
  onScreenChange?: (identity: SessionIdentity | null) => void;
};

type Target = { workspace: Workspace } & (
  | { panel: 'manage' }
  | { panel: 'history'; reviewExecutionId?: string }
  | { panel: 'terminal'; attachment?: Attachment }
);

export function WorkspacePage({ accessError, canManageTenant, onScreenChange, ...identity }: WorkspacePageProps) {
  const current = useTenantStore((state) => isCurrent(identity, state));
  if (!current) return null;
  return (
    <WorkspaceContent
      key={`${identity.userId}:${identity.tenantId}`}
      canManageTenant={canManageTenant}
      accessError={accessError}
      onScreenChange={onScreenChange}
      {...identity}
    />
  );
}

function WorkspaceContent({ accessError, canManageTenant, onScreenChange, ...identity }: WorkspacePageProps) {
  const m = useMessages();
  const [pageToken, setPage] = useState('');
  // The screen owns its target even if a late page omits it or reports it offline.
  const [target, setTarget] = useState<Target | null>(null);
  const [connectOpen, setConnectOpen] = useState(false);
  const [historyBlocked, setHistoryBlocked] = useState(false);
  const queryClient = useQueryClient();
  const isTenantAdmin = canManageTenant ?? false;
  const queryKey = [...portalQueryKeys.currentTenant(identity.tenantId), 'workspaces', identity.userId, pageToken];
  const list = useQuery({
    queryKey,
    enabled: !target && !accessError,
    queryFn: async (context) => {
      if (!isCurrent(identity)) return null;
      const result = await workspaceClient
        .listWorkspaces({ pageToken, pageSize: 20 }, options(identity, context.signal))
        .catch((error) => rejectWorkspaceRead(context, error));
      return isCurrent(identity) ? result : null;
    },
    gcTime: 0,
  });
  if (accessError && !target) return <QueryErrorState {...accessError} />;
  // A late page can report a disabled registration. Absence from a page is not revocation.
  const selected = target && (list.data?.items.find((item) => item.id === target.workspace.id) ?? target.workspace);
  function select(workspace: Workspace, panel: Target['panel']) {
    // A refresh can start before the observer renders the disabled button.
    const page = queryClient.getQueryState(queryKey);
    if (page?.fetchStatus === 'idle' && page.data === list.data && page.error === list.error && isCurrent(identity)) {
      setHistoryBlocked(false);
      setTarget({ workspace, panel });
    }
  }
  const refreshList = () => {
    // Returning from another panel must not reveal a previously authorized page.
    if (target || (list.isError && accessLost(parseApiError(list.error)))) {
      void queryClient.resetQueries({ queryKey, exact: true });
      setHistoryBlocked(false);
      setTarget(null);
    } else void list.refetch();
  };
  const resetPage = () => {
    setHistoryBlocked(false);
    setTarget(null);
    setPage('');
  };
  const error = list.isError && parseApiError(list.error);
  const blocking = !list.data || (error && (accessLost(error) || (!target && isInvalidPageTokenError(error))));
  const showSelectedTitle =
    !blocking &&
    Boolean(target && selected) &&
    (target?.panel !== 'terminal' || selected?.lifecycle === WorkspaceLifecycle.REGISTERED) &&
    !(target?.panel === 'history' && historyBlocked);
  return (
    <div className="mx-auto flex h-full min-h-[420px] w-full max-w-[1400px] flex-col gap-4 overflow-y-auto px-4 py-6 text-ink sm:px-8">
      <div
        className={`flex flex-wrap items-center gap-2 ${showSelectedTitle && selected ? 'justify-between' : 'justify-end'}`}
      >
        {showSelectedTitle && selected && (
          <h1 className="min-w-0 truncate text-[20px] font-medium tracking-[-0.02em]">{selected.name}</h1>
        )}
        <div className="flex flex-wrap items-center gap-2">
          {!target && !blocking && !accessError && (
            <Button size="sm" variant="primary" onClick={() => setConnectOpen(true)}>
              {m.workspace_connect_button()}
            </Button>
          )}
          {target ? (
            <Button size="sm" disabled={!!accessError} onClick={refreshList}>
              {m.common_back()}
            </Button>
          ) : (
            <Button size="sm" loading={list.isFetching} onClick={refreshList}>
              {m.common_refresh()}
            </Button>
          )}
        </div>
      </div>
      {accessError && <InlineRefreshErrorBanner {...accessError} />}
      {!target && list.isPending ? (
        <Spinner label={m.common_loading()} />
      ) : blocking ? (
        <>
          <QueryErrorState
            error={list.error}
            onRetry={refreshList}
            retrying={list.isFetching}
            onResetPage={resetPage}
          />
          {pageToken && error && error.kind === 'network' && (
            <Button className="self-center" size="xs" onClick={resetPage}>
              {m.error_backToFirstPage()}
            </Button>
          )}
        </>
      ) : (
        <>
          {!target && list.isError && (
            <InlineRefreshErrorBanner error={list.error} onRetry={refreshList} retrying={list.isFetching} />
          )}
          {target?.panel === 'manage' && selected ? (
            <WorkspaceDetail
              key={selected.id}
              identity={identity}
              workspace={selected}
              canManageTenant={isTenantAdmin}
              disabled={!!accessError || list.isError}
              terminalUnavailable={unavailable(selected, m)}
              onUpdated={(updated) => {
                setTarget({ workspace: updated, panel: 'manage' });
                queryClient.setQueryData<ListWorkspacesResponse | null>(queryKey, (prev) =>
                  prev ? { ...prev, items: prev.items.map((item) => (item.id === updated.id ? updated : item)) } : prev,
                );
              }}
              onDeleted={refreshList}
              onAccessLost={refreshList}
              onOpenHistory={() => {
                setHistoryBlocked(false);
                setTarget({ workspace: selected, panel: 'history' });
              }}
              onOpenTerminal={() => setTarget({ workspace: selected, panel: 'terminal' })}
            />
          ) : target?.panel === 'history' && selected ? (
            <ExecutionHistory
              key={selected.id}
              identity={identity}
              workspace={selected}
              initialExecutionId={target.reviewExecutionId}
              summaryOnly={!!target.reviewExecutionId || !!accessError || list.isError}
              terminalUnavailable={unavailable(selected, m)}
              onAttach={(attachment) => setTarget({ workspace: selected, panel: 'terminal', attachment })}
              onBlockedChange={setHistoryBlocked}
            />
          ) : target?.panel === 'terminal' && selected?.lifecycle === WorkspaceLifecycle.REGISTERED ? (
            <Suspense fallback={<Spinner label={m.common_loading()} />}>
              <TerminalPanel
                key={target.workspace.id}
                identity={identity}
                workspace={target.workspace}
                attachment={target.attachment}
                paused={!!accessError}
                onReview={(reviewExecutionId) =>
                  setTarget({ workspace: selected, panel: 'history', reviewExecutionId })
                }
                onScreenChange={onScreenChange}
              />
            </Suspense>
          ) : target ? (
            <p role="alert">{m.workspace_invalid()}</p>
          ) : (
            <>
              {!list.data?.items.length && <p className="text-sm text-ink-2">{m.workspace_empty()}</p>}
              <ul className="divide-y divide-line">
                {list.data?.items.map((item) => {
                  const reason = unavailable(item, m);
                  const isRegistered = item.lifecycle === WorkspaceLifecycle.REGISTERED;
                  const isTenantShared = item.ownerScope === WorkspaceOwnerScope.TENANT;
                  const connection = workspaceConnectionState(item);
                  const showVisibleReason = Boolean(reason) && isRegistered && connection === 'online';
                  const showAccessibleReason = Boolean(reason) && isRegistered && connection === 'offline';
                  const connectionBadgeLabel =
                    connection === 'online'
                      ? m.workspace_status_online()
                      : connection === 'offline'
                        ? m.workspace_status_offline()
                        : m.workspace_status_unknown();
                  const connectionBadgeTone =
                    connection === 'online' ? 'ok' : connection === 'offline' ? 'neutral' : 'warning';
                  return (
                    <li key={item.id} className="flex flex-wrap items-center justify-between gap-3 py-3">
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-center gap-2">
                          <p className="break-words font-medium">{item.name}</p>
                          <Badge tone={isTenantShared ? 'accent' : 'surface'}>
                            {isTenantShared ? m.workspace_scope_tenant() : m.workspace_scope_user()}
                          </Badge>
                          <Badge tone={isRegistered ? 'ok' : 'warning'}>
                            {isRegistered ? m.workspace_registered() : m.workspace_disabled()}
                          </Badge>
                          <Badge tone={connectionBadgeTone}>{connectionBadgeLabel}</Badge>
                        </div>
                        <p className="text-xs break-all text-ink-3">{item.id}</p>
                      </div>
                      <div className="flex flex-wrap items-center gap-2">
                        {showVisibleReason && <span className="text-sm text-ink-2">{reason}</span>}
                        {showAccessibleReason && <span className="sr-only">{reason}</span>}
                        <Button size="sm" disabled={list.fetchStatus !== 'idle'} onClick={() => select(item, 'manage')}>
                          {m.workspace_manage()}
                        </Button>
                        <Button
                          size="sm"
                          disabled={list.fetchStatus !== 'idle'}
                          onClick={() => select(item, 'history')}
                        >
                          {m.workspace_history()}
                        </Button>
                        {!reason && !list.isError && (
                          <Button
                            size="sm"
                            disabled={list.fetchStatus !== 'idle'}
                            onClick={() => select(item, 'terminal')}
                          >
                            {m.workspace_select()}
                          </Button>
                        )}
                      </div>
                    </li>
                  );
                })}
              </ul>
              {list.data && (list.data.nextPageToken || list.data.prevPageToken) && (
                <CursorPagination
                  prevPageToken={list.data.prevPageToken}
                  nextPageToken={list.data.nextPageToken}
                  prevLabel={m.common_prev()}
                  nextLabel={m.common_next()}
                  loading={list.isFetching}
                  onNavigate={setPage}
                />
              )}
            </>
          )}
        </>
      )}
      <ConnectDeviceDialog
        open={connectOpen && !target && !blocking && !accessError}
        identity={identity}
        canManageTenant={isTenantAdmin}
        disabled={Boolean(accessError) || blocking}
        onOpenChange={setConnectOpen}
        onRegistered={() => {
          void queryClient.invalidateQueries({ queryKey, exact: true });
        }}
        onAccessLost={() => {
          setConnectOpen(false);
          refreshList();
        }}
      />
    </div>
  );
}
