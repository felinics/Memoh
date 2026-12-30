import { isInvalidPageTokenError, withPassiveSessionActivity } from '@memoh/api-sdk';
import {
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  IconButton,
  Input,
  Menu,
  MenuContent,
  MenuItem,
  MenuTrigger,
  cn,
} from '@memoh/ui';
import { focusManager, useInfiniteQuery, useQueryClient, type InfiniteData } from '@tanstack/react-query';
import {
  Archive,
  ArchiveRestore,
  Bot,
  ChevronDown,
  ChevronRight,
  Clock,
  Copy,
  GitBranch,
  MoreHorizontal,
  Pencil,
  RefreshCw,
  Trash2,
} from 'lucide-react';
import { useEffect, useEffectEvent, useMemo, useState } from 'react';
import { observationClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useLocale, useMessages } from '#shared/i18n';
import { timestampToDate } from '#shared/lib/format';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import {
  chatClient,
  chatConversationsKey,
  currentTenant,
  directoryHead,
  directoryRefreshInterval,
  invalidateConversationDirectory,
  readForTenant,
  useReadActivity,
  type ChatSession,
  type DirectoryItem,
} from './chatHistory';
import { SubagentStatusBadge, useSubagentChildren } from './SubagentWidgets';

// Loading older pages or finishing a slow refresh says nothing about when the head was read.
function firstPageStart(data?: InfiniteData<{ startedAt: number }>) {
  return data?.pages[0]?.startedAt ?? 0;
}

interface ConversationBrowserProps {
  conversationID: string;
  directory: ReturnType<typeof useConversationDirectory>;
  onSelect: (conversationID: string) => void;
  onDeleted?: (conversationID: string) => void;
}

// The shell keeps one observer across navigation and drawer changes.
export function useConversationDirectory(
  session: ChatSession | undefined,
  visible: boolean,
  until: number,
  provisional: ReadonlyMap<string, { preview: string }>,
  includeArchived = false,
  setIncludeArchived?: (value: boolean) => void,
) {
  const tenantId = session?.tenantId ?? '';
  const userId = session?.userId ?? '';
  const principal = useMemo(() => ({ tenantId, userId }), [tenantId, userId]);
  const queryKey = useMemo(() => chatConversationsKey(principal, includeArchived), [principal, includeArchived]);
  const client = useQueryClient();
  const activity = useReadActivity();
  const query = useInfiniteQuery({
    queryKey,
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      readForTenant(principal, signal, async (options) => {
        const startedAt = Date.now();
        const { refresh } = directoryHead(client, queryKey);
        const { items, nextPageToken } = await observationClient.listConversations(
          { pageToken: pageParam, pageSize: 15, ...(includeArchived ? { includeArchived: true } : {}) },
          activity.passive(signal) ? withPassiveSessionActivity(options) : options,
        );
        return { items, nextPageToken, startedAt, refresh };
      }),
    getNextPageParam: ({ nextPageToken }, _pages, _lastToken, tokens) =>
      nextPageToken && !tokens.includes(nextPageToken) ? nextPageToken : undefined,
    enabled: ({ state }) => !!session && (visible || firstPageStart(state.data) < until),
    staleTime: directoryRefreshInterval,
  });
  const { data, isSuccess, fetchStatus } = query;
  const entry = directoryHead(client, queryKey).query;
  // Own the tick so a manual refetch of the same key never looks like a poll.
  const poll = useEffectEvent(() => {
    if (!focusManager.isFocused() || !currentTenant(principal) || entry?.state.fetchStatus !== 'idle') return;
    if (directoryHead(client, queryKey).query !== entry) return;
    void activity.start(() => query.refetch({ cancelRefetch: false }));
  });
  useEffect(() => {
    if (!entry || !isSuccess || fetchStatus !== 'idle' || !data || !currentTenant(principal)) return undefined;
    const head = directoryHead(client, queryKey);
    const { state } = entry;
    if (entry !== head.query || state.data !== data || state.status !== 'success' || state.fetchStatus !== 'idle')
      return undefined;
    if (head.pending) {
      void client.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false });
      return undefined;
    }
    const remaining = until - firstPageStart(data);
    let delay = directoryRefreshInterval * data.pages.length;
    if (remaining > 0) {
      delay = Math.max(directoryRefreshInterval, Math.min(delay, remaining));
    } else if (!visible) return undefined;
    else if (!data.pages.some((page) => page.items.some((item) => item.turnOpen || (item.activeChildCount ?? 0) > 0))) {
      if (!data.pages.some((page) => page.items.some((item) => item.waiting))) return undefined;
      delay *= 4;
    }
    const timer = setInterval(poll, delay);
    return () => clearInterval(timer);
  }, [client, data, entry, fetchStatus, isSuccess, principal, queryKey, until, visible]);
  const byId = useMemo(() => {
    const items = new Map<string, DirectoryItem>();
    for (const page of data?.pages ?? []) {
      for (const item of page.items) {
        if (!items.has(item.conversationId)) items.set(item.conversationId, item);
      }
    }
    return items;
  }, [data]);
  return {
    query,
    queryKey,
    principal,
    byId,
    provisional,
    includeArchived,
    setIncludeArchived,
    firstPageStartedAt: firstPageStart(data),
  };
}

function conversationDisplayTitle(item: { title?: string; preview: string; conversationId: string }) {
  return item.title?.trim() || item.preview.trim() || item.conversationId;
}

export function ConversationBrowser({ conversationID, directory, onSelect, onDeleted }: ConversationBrowserProps) {
  const { query, queryKey, principal, byId, provisional, includeArchived, setIncludeArchived } = directory;
  const { dataUpdatedAt } = query;
  const { locale } = useLocale();
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const [renaming, setRenaming] = useState<{ id: string; title: string } | null>(null);
  const [deleting, setDeleting] = useState<{ id: string; label: string } | null>(null);
  const [mutating, setMutating] = useState(false);
  const [mutationError, setMutationError] = useState<unknown>(null);
  const [expandedParents, setExpandedParents] = useState<Record<string, boolean>>({});
  const remote = useMemo(() => {
    const today = new Date(dataUpdatedAt).toDateString();
    const clock = new Intl.DateTimeFormat(locale, { timeStyle: 'short' });
    const date = new Intl.DateTimeFormat(locale, { dateStyle: 'short' });
    return Array.from(byId.values(), (item) => {
      const updated = timestampToDate(item.updatedAt ?? item.createdAt);
      const time = updated && (updated.toDateString() === today ? clock : date).format(updated);
      return { item, updated, time, persisted: true };
    });
  }, [byId, dataUpdatedAt, locale]);

  const local = [];
  for (const [conversationId, { preview }] of provisional) {
    if (byId.has(conversationId) || !preview.trim()) continue;
    const item = {
      conversationId,
      preview,
      title: '',
      turnOpen: false,
      waiting: false,
      archivedAt: undefined,
      childCount: 0,
      activeChildCount: 0,
    };
    local.push({ item, updated: undefined, time: undefined, persisted: false });
  }
  const rows = [...local, ...remote];
  const refresh = () => void query.refetch({ cancelRefetch: false });
  const loadMore = () => void query.fetchNextPage({ cancelRefetch: false });
  const invalidToken = query.isError && isInvalidPageTokenError(query.error);
  const refreshFailed = query.isRefetchError && !invalidToken;

  async function submitRename() {
    if (!renaming || mutating || !currentTenant(principal)) return;
    setMutating(true);
    setMutationError(null);
    try {
      const controller = new AbortController();
      await readForTenant(principal, controller.signal, (options) =>
        chatClient.renameConversation({ conversationId: renaming.id, title: renaming.title.trim() }, options),
      );
      setRenaming(null);
      invalidateConversationDirectory(queryClient, principal);
    } catch (error) {
      setMutationError(error);
    } finally {
      setMutating(false);
    }
  }

  async function toggleArchive(id: string, archived: boolean) {
    if (mutating || !currentTenant(principal)) return;
    setMutating(true);
    setMutationError(null);
    try {
      const controller = new AbortController();
      await readForTenant(principal, controller.signal, (options) =>
        chatClient.setConversationArchived({ conversationId: id, archived }, options),
      );
      invalidateConversationDirectory(queryClient, principal);
    } catch (error) {
      setMutationError(error);
    } finally {
      setMutating(false);
    }
  }

  async function confirmDelete() {
    if (!deleting || mutating || !currentTenant(principal)) return;
    setMutating(true);
    setMutationError(null);
    try {
      const controller = new AbortController();
      await readForTenant(principal, controller.signal, (options) =>
        chatClient.deleteConversation({ conversationId: deleting.id }, options),
      );
      const deletedId = deleting.id;
      setDeleting(null);
      invalidateConversationDirectory(queryClient, principal);
      onDeleted?.(deletedId);
    } catch (error) {
      setMutationError(error);
    } finally {
      setMutating(false);
    }
  }

  return (
    <section className="min-w-0 pt-2 pb-1" aria-label={m.chat_history_title()}>
      <div className="flex items-center justify-between gap-1 pr-1 pl-2.5">
        <h2 className="truncate text-xs font-medium text-ink-3">{m.chat_history_title()}</h2>
        <div className="flex shrink-0 items-center gap-0.5">
          {setIncludeArchived && (
            <IconButton
              quiet
              size="sm"
              label={m.chat_session_showArchived()}
              aria-pressed={includeArchived}
              onClick={() => setIncludeArchived(!includeArchived)}
              className={cn('hover:bg-rail-hover max-md:size-9', includeArchived && 'bg-rail-selected text-ink')}
            >
              <Archive size={14} aria-hidden="true" />
            </IconButton>
          )}
          <IconButton
            quiet
            size="sm"
            label={m.common_refresh()}
            disabled={query.fetchStatus !== 'idle'}
            onClick={refresh}
            className="hover:bg-rail-hover max-md:size-9"
          >
            <RefreshCw size={14} aria-hidden="true" />
          </IconButton>
        </div>
      </div>
      {mutationError !== null && (
        <p role="alert" className="px-2.5 py-1 text-xs text-danger">
          {formatError(mutationError)}
        </p>
      )}
      {refreshFailed && <InlineRefreshErrorBanner error={query.error} onRetry={refresh} retrying={query.isFetching} />}
      {(query.isPending || query.isPaused) && (
        <output className="block px-2.5 py-2 text-[13px] text-ink-3">
          {query.isPaused ? m.error_offlineBanner() : m.common_loading()}
        </output>
      )}
      {query.isSuccess && !rows.length && !query.hasNextPage && (
        <p className="px-2.5 py-2 text-[13px] text-ink-3">{m.chat_history_empty()}</p>
      )}
      <ul data-sentry-block="" className="space-y-0.5">
        {rows.map(({ item, updated, time, persisted }) => {
          const selected = item.conversationId === conversationID;
          const displayLabel = conversationDisplayTitle(item);
          const isArchived = !!item.archivedAt;
          const childCount = item.childCount ?? 0;
          const activeChildCount = item.activeChildCount ?? 0;
          const expanded = !!expandedParents[item.conversationId];
          const canDelete = !item.turnOpen && !item.waiting && activeChildCount === 0;
          return (
            <li key={item.conversationId} className="space-y-0.5">
              <div className="group relative flex items-center">
                {childCount > 0 && (
                  <button
                    type="button"
                    aria-label={m.chat_subagent_expandChildren()}
                    aria-expanded={expanded}
                    onClick={() =>
                      setExpandedParents((prev) => ({ ...prev, [item.conversationId]: !prev[item.conversationId] }))
                    }
                    className="mr-0.5 inline-flex size-6 shrink-0 cursor-pointer items-center justify-center rounded text-ink-3 hover:bg-rail-hover hover:text-ink"
                  >
                    {expanded ? (
                      <ChevronDown size={13} aria-hidden="true" />
                    ) : (
                      <ChevronRight size={13} aria-hidden="true" />
                    )}
                  </button>
                )}
                <button
                  type="button"
                  aria-current={selected ? 'true' : undefined}
                  className={cn(
                    'flex h-9 min-w-0 flex-1 cursor-pointer items-center gap-2 rounded-item px-2.5 text-left text-[14px] outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset max-md:h-11',
                    childCount > 0 && 'pl-1.5',
                    persisted && 'pr-8',
                    selected
                      ? 'bg-rail-selected font-medium text-ink'
                      : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                  )}
                  onClick={() => {
                    if (currentTenant(principal)) onSelect(item.conversationId);
                  }}
                >
                  {item.turnOpen ? (
                    <span className="size-1.5 shrink-0 rounded-full bg-accent" title={m.chat_history_active()}>
                      <span className="sr-only">{m.chat_history_active()}</span>
                    </span>
                  ) : item.waiting ? (
                    <span className="inline-flex shrink-0 items-center text-ink-3" title={m.chat_history_waiting()}>
                      <Clock size={12} aria-hidden="true" />
                      <span className="sr-only">{m.chat_history_waiting()}</span>
                    </span>
                  ) : null}
                  <span dir="auto" className="min-w-0 flex-1 truncate">
                    {displayLabel}
                  </span>
                  {childCount > 0 && (
                    <span
                      className={cn(
                        'inline-flex shrink-0 items-center gap-0.5 rounded-full px-1.5 py-0.5 text-[10px] font-medium',
                        activeChildCount > 0 ? 'bg-accent/15 text-accent' : 'bg-hover text-ink-3',
                      )}
                      title={m.chat_subagent_listLabel({ count: childCount.toString() })}
                    >
                      <GitBranch size={9} aria-hidden="true" />
                      {childCount}
                    </span>
                  )}
                  {isArchived && (
                    <span className="shrink-0 rounded bg-hover px-1 py-0.5 text-[10px] font-normal text-ink-3">
                      {m.chat_session_archived()}
                    </span>
                  )}
                  {updated && (
                    <time
                      className="shrink-0 text-xs font-normal text-ink-3 tabular-nums"
                      dateTime={updated.toISOString()}
                      title={updated.toLocaleString(locale)}
                    >
                      {time}
                    </time>
                  )}
                </button>
                {persisted && (
                  <div className="absolute right-1 opacity-0 transition-opacity focus-within:opacity-100 group-hover:opacity-100 max-md:opacity-100">
                    <Menu>
                      <MenuTrigger
                        render={
                          <IconButton quiet size="xs" label={m.chat_session_menu()} className="hover:bg-rail-hover">
                            <MoreHorizontal size={14} aria-hidden="true" />
                          </IconButton>
                        }
                      />
                      <MenuContent align="end" className="w-44">
                        <MenuItem
                          onClick={() => {
                            void navigator.clipboard?.writeText(item.conversationId);
                          }}
                        >
                          <Copy size={13} aria-hidden="true" />
                          {m.chat_session_copyId()}
                        </MenuItem>
                        <MenuItem
                          onClick={() => {
                            setMutationError(null);
                            setRenaming({ id: item.conversationId, title: item.title ?? '' });
                          }}
                        >
                          <Pencil size={13} aria-hidden="true" />
                          {m.chat_session_rename()}
                        </MenuItem>
                        <MenuItem
                          disabled={mutating}
                          onClick={() => void toggleArchive(item.conversationId, !isArchived)}
                        >
                          {isArchived ? (
                            <ArchiveRestore size={13} aria-hidden="true" />
                          ) : (
                            <Archive size={13} aria-hidden="true" />
                          )}
                          {isArchived ? m.chat_session_unarchive() : m.chat_session_archive()}
                        </MenuItem>
                        <MenuItem
                          disabled={!canDelete || mutating}
                          className="text-danger"
                          onClick={() => {
                            if (!canDelete) return;
                            setMutationError(null);
                            setDeleting({ id: item.conversationId, label: displayLabel });
                          }}
                        >
                          <Trash2 size={13} aria-hidden="true" />
                          {m.chat_session_delete()}
                        </MenuItem>
                      </MenuContent>
                    </Menu>
                  </div>
                )}
              </div>
              {childCount > 0 && expanded && (
                <SidebarSubagentList
                  principal={principal}
                  parentConversationId={item.conversationId}
                  selectedConversationId={conversationID}
                  includeArchived={includeArchived}
                  onSelect={onSelect}
                />
              )}
            </li>
          );
        })}
      </ul>
      {renaming && (
        <Dialog
          open
          title={m.chat_session_renameTitle()}
          onOpenChange={(open) => !open && !mutating && setRenaming(null)}
        >
          <form
            onSubmit={(event) => {
              event.preventDefault();
              void submitRename();
            }}
          >
            <DialogBody>
              <label className="block space-y-1.5 text-sm">
                <span>{m.chat_session_titleLabel()}</span>
                <Input
                  autoFocus
                  maxLength={200}
                  value={renaming.title}
                  placeholder={m.chat_session_titlePlaceholder()}
                  onChange={(event) => setRenaming({ ...renaming, title: event.target.value })}
                />
              </label>
            </DialogBody>
            <DialogFooter>
              <Button type="button" variant="ghost" disabled={mutating} onClick={() => setRenaming(null)}>
                {m.common_cancel()}
              </Button>
              <Button type="submit" variant="primary" loading={mutating}>
                {m.common_save()}
              </Button>
            </DialogFooter>
          </form>
        </Dialog>
      )}
      {deleting && (
        <Dialog
          open
          title={m.chat_session_deleteTitle()}
          description={m.chat_session_deleteBody()}
          onOpenChange={(open) => !open && !mutating && setDeleting(null)}
        >
          <DialogBody>
            <p className="truncate text-sm font-medium text-ink" dir="auto">
              {deleting.label}
            </p>
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="ghost" disabled={mutating} onClick={() => setDeleting(null)}>
              {m.common_cancel()}
            </Button>
            <Button type="button" variant="danger" loading={mutating} onClick={() => void confirmDelete()}>
              {m.chat_session_delete()}
            </Button>
          </DialogFooter>
        </Dialog>
      )}
      {query.isError && !refreshFailed ? (
        <QueryErrorState
          compact
          error={query.error}
          onResetPage={() => void queryClient.resetQueries({ queryKey, exact: true })}
          onRetry={invalidToken ? undefined : query.isFetchNextPageError ? loadMore : refresh}
          retrying={query.isFetching}
        />
      ) : query.hasNextPage ? (
        <Button
          type="button"
          size="sm"
          variant="ghost"
          className="mt-1 w-full text-ink-2 hover:bg-rail-hover max-md:h-11"
          disabled={query.fetchStatus !== 'idle'}
          loading={query.isFetchingNextPage}
          onClick={loadMore}
        >
          {m.chat_history_more()}
        </Button>
      ) : null}
    </section>
  );
}

function SidebarSubagentList({
  principal,
  parentConversationId,
  selectedConversationId,
  includeArchived,
  onSelect,
}: {
  principal: { tenantId: string; userId: string };
  parentConversationId: string;
  selectedConversationId: string;
  includeArchived: boolean;
  onSelect: (conversationId: string) => void;
}) {
  const m = useMessages();
  const query = useSubagentChildren(principal, parentConversationId, true, includeArchived);
  const children = query.items;
  const loadMore = () => void query.fetchNextPage({ cancelRefetch: false });
  const refresh = () => void query.refetch({ cancelRefetch: false });
  if (query.isPending) {
    return <p className="py-1 pl-7 text-[12px] text-ink-3">{m.common_loading()}</p>;
  }
  if (query.isError && !children.length) {
    return (
      <div className="ml-3 border-l border-border/60 pl-2.5">
        <QueryErrorState compact error={query.error} onRetry={refresh} retrying={query.isFetching} />
      </div>
    );
  }
  if (!children.length && !query.hasNextPage && !query.isFetchNextPageError) return null;
  return (
    <div className="ml-3 space-y-0.5 border-l border-border/60 pl-2.5" data-testid="sidebar-subagent-list">
      {query.isRefetchError && !query.isFetchNextPageError && (
        <InlineRefreshErrorBanner error={query.error} onRetry={refresh} retrying={query.isFetching} />
      )}
      <ul className="space-y-0.5">
        {children.map((child) => {
          const selected = child.conversationId === selectedConversationId;
          const label = conversationDisplayTitle(child);
          return (
            <li key={child.conversationId}>
              <button
                type="button"
                aria-current={selected ? 'true' : undefined}
                onClick={() => {
                  if (currentTenant(principal)) onSelect(child.conversationId);
                }}
                className={cn(
                  'flex h-8 w-full min-w-0 cursor-pointer items-center gap-1.5 rounded-item px-2 text-left text-[13px] outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset',
                  selected
                    ? 'bg-rail-selected font-medium text-ink'
                    : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                )}
              >
                <Bot size={12} className="shrink-0 text-ink-3" aria-hidden="true" />
                <span dir="auto" className="min-w-0 flex-1 truncate">
                  {label}
                </span>
                <SubagentStatusBadge item={child} />
              </button>
            </li>
          );
        })}
      </ul>
      {query.isFetchNextPageError ? (
        <div role="alert" className="flex items-center justify-between gap-1 px-2 py-1 text-[12px] text-danger">
          <span className="truncate">{m.chat_subagent_loadMoreFailed()}</span>
          <Button type="button" size="xs" variant="ghost" disabled={query.isFetchingNextPage} onClick={loadMore}>
            {m.common_retry()}
          </Button>
        </div>
      ) : query.hasNextPage ? (
        <Button
          type="button"
          size="xs"
          variant="ghost"
          className="w-full text-ink-2 hover:bg-rail-hover"
          disabled={query.isFetchingNextPage}
          loading={query.isFetchingNextPage}
          onClick={loadMore}
        >
          {m.chat_subagent_loadMore()}
        </Button>
      ) : null}
    </div>
  );
}
