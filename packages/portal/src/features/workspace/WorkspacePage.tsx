import {
  EnvironmentAvailability,
  isInvalidPageTokenError,
  parseApiError,
  WorkspaceLifecycle,
  type Workspace,
} from '@memoh/api-sdk';
import { Button, CursorPagination, Spinner } from '@memoh/ui';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Suspense, useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { useTenantStore } from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner, type InlineRefreshErrorBannerProps } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { lazyPanel } from '#shared/ui/lazyPanel';
import { ExecutionHistory } from './ExecutionHistory';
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
  if (env?.availability !== EnvironmentAvailability.ONLINE) return m.workspace_offline();
  if (!env.process || !env.processInspection || !env.pty) return m.workspace_unsupported();
  return null;
}

type WorkspacePageProps = SessionIdentity & {
  accessError?: InlineRefreshErrorBannerProps | null;
  onScreenChange?: (identity: SessionIdentity | null) => void;
};

type Target = { workspace: Workspace } & (
  | { panel: 'history'; reviewExecutionId?: string }
  | { panel: 'terminal'; attachment?: Attachment }
);

export function WorkspacePage({ accessError, onScreenChange, ...identity }: WorkspacePageProps) {
  const m = useMessages();
  const current = useTenantStore((state) => isCurrent(identity, state));
  const [pageToken, setPage] = useState('');
  // The screen owns its target even if a late page omits it or reports it offline.
  const [target, setTarget] = useState<Target | null>(null);
  const queryClient = useQueryClient();
  const queryKey = [...portalQueryKeys.currentTenant(identity.tenantId), 'workspaces', identity.userId, pageToken];
  const list = useQuery({
    queryKey,
    enabled: current && !target && !accessError,
    queryFn: async (context) => {
      if (!isCurrent(identity)) return null;
      const result = await workspaceClient
        .listWorkspaces({ pageToken, pageSize: 20 }, options(identity, context.signal))
        .catch((error) => rejectWorkspaceRead(context, error));
      return isCurrent(identity) ? result : null;
    },
    gcTime: 0,
  });
  if (!current) return null;
  if (accessError && !target) return <QueryErrorState {...accessError} />;
  // A late page can report a disabled registration. Absence from a page is not revocation.
  const selected = target && (list.data?.items.find((item) => item.id === target.workspace.id) ?? target.workspace);
  function select(workspace: Workspace, panel: Target['panel']) {
    // A refresh can start before the observer renders the disabled button.
    const page = queryClient.getQueryState(queryKey);
    if (page?.fetchStatus === 'idle' && page.data === list.data && page.error === list.error && isCurrent(identity)) {
      setTarget({ workspace, panel });
    }
  }
  const refreshList = () => {
    // Returning from another panel must not reveal a previously authorized page.
    if (target || (list.isError && accessLost(parseApiError(list.error)))) {
      void queryClient.resetQueries({ queryKey, exact: true });
      setTarget(null);
    } else void list.refetch();
  };
  const resetPage = () => {
    setTarget(null);
    setPage('');
  };
  const error = list.isError && parseApiError(list.error);
  const blocking = !list.data || (error && (accessLost(error) || (!target && isInvalidPageTokenError(error))));
  return (
    <div className="mx-auto flex h-full min-h-[420px] w-full max-w-[1400px] flex-col gap-4 overflow-y-auto px-4 py-6 text-ink sm:px-8">
      <div className="flex items-center justify-between gap-2">
        <h1 className="text-[20px] font-medium tracking-[-0.02em]">{m.workspace_terminal()}</h1>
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
          {target?.panel === 'history' && selected ? (
            <ExecutionHistory
              key={selected.id}
              identity={identity}
              workspace={selected}
              initialExecutionId={target.reviewExecutionId}
              summaryOnly={!!target.reviewExecutionId || !!accessError || list.isError}
              terminalUnavailable={unavailable(selected, m)}
              onAttach={(attachment) => setTarget({ workspace: selected, panel: 'terminal', attachment })}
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
              <p className="text-sm text-ink-2">
                {list.data?.items.length ? m.workspace_choose() : m.workspace_empty()}
              </p>
              <ul className="divide-y divide-line">
                {list.data?.items.map((item) => {
                  const reason = unavailable(item, m);
                  return (
                    <li key={item.id} className="flex flex-wrap items-center justify-between gap-3 py-3">
                      <div className="min-w-0">
                        <p className="break-words font-medium">{item.name}</p>
                        <p className="text-xs break-all text-ink-3">{item.id}</p>
                      </div>
                      <div className="flex flex-wrap items-center gap-2">
                        {reason && <span className="text-sm text-ink-2">{reason}</span>}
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
    </div>
  );
}
