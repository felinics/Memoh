import {
  EnvironmentAvailability,
  ExecutionExitKind,
  ExecutionPhase,
  WorkspaceLifecycle,
  isInvalidPageTokenError,
  parseApiError,
  type Execution,
  type Workspace,
} from '@memoh/api-sdk';
import { AlertDialog, Button, CursorPagination, Spinner } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useLayoutEffect, useRef, useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { ExecutionSummary } from './ExecutionSummary';
import {
  accessLost,
  executionClient,
  isCurrent,
  isExecutionId,
  options,
  processClient,
  rejectWorkspaceRead,
  type Attachment,
  type SessionIdentity,
} from './pty';

type HistoryProps = {
  identity: SessionIdentity;
  workspace: Workspace;
  initialExecutionId?: string;
  summaryOnly: boolean;
  terminalUnavailable: string | null;
  onAttach: (attachment: Attachment) => void;
  onBlockedChange?: (blocked: boolean) => void;
};

export function ExecutionHistory(props: HistoryProps) {
  const { workspace, identity, onBlockedChange } = props;
  const m = useMessages();
  const [pageToken, setPage] = useState('');
  const [executionId, setExecutionId] = useState(props.initialExecutionId ?? '');
  const [stopDenial, setStopDenial] = useState<{ error: unknown } | null>(null);
  const workspaceId = workspace.id;
  const client = useQueryClient();
  const queryKey = [
    ...portalQueryKeys.currentTenant(identity.tenantId),
    'executions',
    identity.userId,
    workspaceId,
    ...(executionId ? ['detail', executionId] : ['page', pageToken]),
  ];
  const query = useQuery({
    queryKey,
    gcTime: 0,
    staleTime: 0,
    queryFn: async (context) => {
      if (!isCurrent(identity)) return null;
      const call = options(identity, context.signal);
      const reject = (error: unknown) => rejectWorkspaceRead(context, error);
      if (executionId) {
        const { execution } = await executionClient.getExecution({ workspaceId, executionId }, call).catch(reject);
        if (!isCurrent(identity) || execution?.workspaceId !== workspaceId || execution.executionId !== executionId)
          return null;
        return { execution };
      }
      const page = await executionClient.listExecutions({ workspaceId, pageSize: 20, pageToken }, call).catch(reject);
      if (
        !isCurrent(identity) ||
        page.items.some((item) => item.workspaceId !== workspaceId || !isExecutionId(item.executionId))
      )
        return null;
      return { page };
    },
  });
  const error = query.error && parseApiError(query.error);
  const blocked = !query.data || (error && (accessLost(error) || isInvalidPageTokenError(error)));
  useLayoutEffect(() => {
    onBlockedChange?.(Boolean(blocked));
  }, [blocked, onBlockedChange]);
  const onDenied = (reason: unknown) => {
    // Discard any in-flight summary. Only a fresh read can restore execution details.
    void client.cancelQueries({ queryKey, exact: true });
    client.setQueryData(queryKey, null);
    setStopDenial({ error: reason });
  };
  const refresh = () => {
    if (blocked) {
      void client.resetQueries({ queryKey, exact: true });
    } else void query.refetch();
  };
  const current = () => {
    const state = client.getQueryState(queryKey);
    return (
      isCurrent(identity) && state?.fetchStatus === 'idle' && state.status === 'success' && state.data === query.data
    );
  };
  const busy = query.fetchStatus !== 'idle';
  const page = query.data?.page;
  const item = query.data?.execution;
  return (
    <section data-sentry-block="" className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-baseline gap-2">
          {!blocked && <span className="min-w-0 truncate text-sm text-ink-2">{workspace.name}</span>}
          <h2 className="font-medium">{executionId ? m.workspace_details() : m.workspace_history()}</h2>
        </div>
        <div className="flex gap-2">
          {executionId && (
            <Button size="sm" onClick={() => setExecutionId('')}>
              {m.workspace_history()}
            </Button>
          )}
          {!blocked && (
            <Button size="sm" loading={busy} onClick={refresh}>
              {m.common_refresh()}
            </Button>
          )}
        </div>
      </div>
      {query.isPending ? (
        <Spinner label={m.common_loading()} />
      ) : blocked ? (
        <>
          <QueryErrorState
            error={query.error ?? stopDenial?.error}
            onRetry={refresh}
            retrying={busy}
            onResetPage={() => setPage('')}
          />
          {!executionId && pageToken && error?.kind === 'network' && (
            <Button className="self-center" size="xs" onClick={() => setPage('')}>
              {m.error_backToFirstPage()}
            </Button>
          )}
        </>
      ) : (
        <>
          {query.isError && <InlineRefreshErrorBanner error={query.error} onRetry={refresh} retrying={busy} />}
          {item && (
            <ExecutionDetail
              key={item.executionId}
              {...props}
              summaryOnly={props.summaryOnly || !!stopDenial}
              item={item}
              current={current}
              busy={busy || query.isError}
              refresh={refresh}
              onDenied={onDenied}
            />
          )}
          {page && (
            <>
              {!page.items.length && <p className="text-sm text-ink-2">{m.workspace_no_executions()}</p>}
              <ul className="divide-y divide-line">
                {page.items.map((row) => (
                  <li key={row.executionId} className="flex flex-wrap items-center justify-between gap-3 py-3">
                    <ExecutionSummary item={row} />
                    <Button
                      size="sm"
                      disabled={busy || query.isError}
                      onClick={() => {
                        if (current()) setExecutionId(row.executionId);
                      }}
                    >
                      {m.workspace_details()}
                    </Button>
                  </li>
                ))}
              </ul>
              <CursorPagination
                prevPageToken={page.prevPageToken}
                nextPageToken={page.nextPageToken}
                prevLabel={m.common_prev()}
                nextLabel={m.common_next()}
                loading={busy}
                onNavigate={setPage}
              />
            </>
          )}
        </>
      )}
    </section>
  );
}

function ExecutionDetail({
  item,
  workspace,
  identity,
  summaryOnly,
  terminalUnavailable,
  onAttach,
  busy,
  current,
  refresh,
  onDenied,
}: HistoryProps & {
  item: Execution;
  busy: boolean;
  current: () => boolean;
  refresh: () => void;
  onDenied: (error: unknown) => void;
}) {
  const m = useMessages();
  const [confirm, setConfirm] = useState(false);
  const request = useRef<AbortController | null>(null);
  useLayoutEffect(() => () => request.current?.abort(), []);
  const { workspaceId, executionId } = item;
  const stop = useMutation({
    retry: false,
    networkMode: 'always',
    gcTime: 0,
    mutationFn: async (signal: AbortSignal): Promise<'accepted' | 'revoked' | 'stale'> => {
      if (signal.aborted || !current()) return 'stale';
      const { process } = await processClient.killProcess({ workspaceId, executionId }, options(identity, signal));
      if (signal.aborted || !isCurrent(identity)) return 'stale';
      if (process?.workspaceId !== workspaceId || process.executionId !== executionId || process.accessRevokedAt) {
        return 'revoked';
      }
      return 'accepted';
    },
  });
  const available = !summaryOnly && workspace.lifecycle === WorkspaceLifecycle.REGISTERED && !item.accessRevoked;
  const pending = [ExecutionPhase.REGISTERED, ExecutionPhase.START_UNCONFIRMED, ExecutionPhase.RUNNING].includes(
    item.phase,
  );
  const canStop = available && pending && stop.isIdle;
  const canOpen =
    available &&
    !terminalUnavailable &&
    item.exitKind !== ExecutionExitKind.NOT_STARTED &&
    (pending || item.phase === ExecutionPhase.FINISHED);
  const open = () => {
    if (current()) onAttach({ executionId, summary: item });
  };
  return (
    <div className="space-y-4 rounded-[var(--radius-control)] border border-line p-4">
      <ExecutionSummary item={item} detail />
      {terminalUnavailable && workspace.environment?.availability !== EnvironmentAvailability.ONLINE && (
        <p className="text-sm text-ink-2">{terminalUnavailable}</p>
      )}
      <div className="flex flex-wrap gap-2">
        {canOpen && (
          <Button disabled={busy || stop.isPending} onClick={open}>
            {pending ? m.workspace_resume() : m.workspace_view_output()}
          </Button>
        )}
        {canStop && (
          <Button
            variant="danger"
            disabled={busy}
            onClick={() => {
              if (current()) setConfirm(true);
            }}
          >
            {m.workspace_stop()}
          </Button>
        )}
      </div>
      <AlertDialog
        open={confirm && canStop && !busy}
        onOpenChange={setConfirm}
        title={m.workspace_stop_title()}
        description={m.workspace_stop_description()}
        detail={<code data-sentry-block="">{executionId}</code>}
        confirmLabel={m.workspace_confirm_stop()}
        cancelLabel={m.common_cancel()}
        onConfirm={() => {
          if (!confirm || !canStop || !current() || request.current) return;
          setConfirm(false);
          request.current = new AbortController();
          stop.mutate(request.current.signal, {
            onSettled: (receipt, error) => {
              if (!isCurrent(identity) || request.current?.signal.aborted) return;
              if (receipt === 'accepted') refresh();
              else if (receipt === 'revoked' || (error && accessLost(parseApiError(error)))) onDenied(error);
              // Lost or unconfirmed stop replies show no prompt and never fake an exit.
            },
          });
        }}
      />
    </div>
  );
}
