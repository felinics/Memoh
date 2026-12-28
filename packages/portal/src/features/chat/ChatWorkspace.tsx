import {
  createClient,
  EnvironmentAvailability,
  WorkspaceLifecycle,
  WorkspaceService,
  type Workspace,
} from '@memoh/api-sdk';
import { Button, CursorPagination, Dialog, DialogBody, DialogFooter, Input, Spinner } from '@memoh/ui';
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query';
import { FolderOpen } from 'lucide-react';
import { useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport } from '#shared/api/transport';
import { usePortalAccess, useWorkspaceSession } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { currentTenant, readForTenant, type ChatSession } from './chatHistory';
import type { ChatWorkspace } from './chatTurn';

export const workspaceClient = createClient(WorkspaceService, portalTransport);

type Choice = ChatWorkspace & { scope: string; pageToken: string; confirmed: boolean };

function isRegistered(item: Workspace) {
  return item.lifecycle === WorkspaceLifecycle.REGISTERED;
}

export function useChatWorkspace(session: ChatSession, enabled: boolean) {
  const m = useMessages();
  const client = useQueryClient();
  const access = usePortalAccess();
  const { allowed, current, userId } = useWorkspaceSession(access);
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
  } else if (choice?.workspaceId && (!selected || list.isError || list.isPlaceholderData)) {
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
  function openPage(pageToken: string) {
    if (scope) setChoice({ scope, pageToken, workspaceId: '', workingDirectory: '.', confirmed: false });
  }
  function clear() {
    setChoice(null);
  }

  const directory = choice?.workingDirectory ?? '';
  const valid = !!directory.trim() && !directory.includes('\0') && new TextEncoder().encode(directory).length <= 4096;
  const binding = choice?.confirmed && selected ? { workspaceId: selected.id, workingDirectory: directory } : undefined;
  const ready = !choice || (!!binding && idle);
  let control = null;
  if (scope && !choice) {
    control = (
      <Button size="xs" variant="ghost" className="self-start" onClick={() => openPage('')}>
        <FolderOpen size={14} aria-hidden="true" />
        {m.chat_workspace_choose()}
      </Button>
    );
  } else if (binding && selected) {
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
        <Button size="xs" variant="ghost" onClick={clear}>
          {m.common_clear()}
        </Button>
      </div>
    );
  } else if (choice) {
    control = (
      <Dialog
        open
        title={m.chat_workspace_choose()}
        description={m.chat_workspace_access()}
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
                        onChange={() => setChoice({ ...choice, workspaceId: item.id, workingDirectory: '.' })}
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
                onNavigate={openPage}
              />
              {selected && (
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
              )}
            </>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" onClick={clear}>
            {m.common_cancel()}
          </Button>
          <Button
            variant="primary"
            disabled={!selected || !idle || !valid}
            onClick={() => {
              if (canBind()) setChoice({ ...choice, confirmed: true });
            }}
          >
            {m.chat_workspace_confirm()}
          </Button>
        </DialogFooter>
      </Dialog>
    );
  }
  return { control, binding, ready, canSubmit: () => !choice || (ready && canBind()) };
}
