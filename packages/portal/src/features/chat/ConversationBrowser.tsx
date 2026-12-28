import { isInvalidPageTokenError, withPassiveSessionActivity } from '@memoh/api-sdk';
import { Button, IconButton, cn } from '@memoh/ui';
import { focusManager, useInfiniteQuery, useQueryClient, type InfiniteData } from '@tanstack/react-query';
import { Clock, RefreshCw } from 'lucide-react';
import { useEffect, useEffectEvent, useMemo } from 'react';
import { observationClient } from '#shared/api/clients';
import { useLocale, useMessages } from '#shared/i18n';
import { timestampToDate } from '#shared/lib/format';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import {
  chatConversationsKey,
  currentTenant,
  directoryHead,
  directoryRefreshInterval,
  readForTenant,
  useReadActivity,
  type ChatSession,
  type DirectoryItem,
} from './chatHistory';

// Loading older pages or finishing a slow refresh says nothing about when the head was read.
function firstPageStart(data?: InfiniteData<{ startedAt: number }>) {
  return data?.pages[0]?.startedAt ?? 0;
}

interface ConversationBrowserProps {
  conversationID: string;
  directory: ReturnType<typeof useConversationDirectory>;
  onSelect: (conversationID: string) => void;
}

// The shell keeps one observer across navigation and drawer changes.
export function useConversationDirectory(
  session: ChatSession | undefined,
  visible: boolean,
  until: number,
  provisional: ReadonlyMap<string, { preview: string }>,
) {
  const tenantId = session?.tenantId ?? '';
  const userId = session?.userId ?? '';
  const principal = useMemo(() => ({ tenantId, userId }), [tenantId, userId]);
  const queryKey = useMemo(() => chatConversationsKey(principal), [principal]);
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
          { pageToken: pageParam, pageSize: 15 },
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
    else if (!data.pages.some((page) => page.items.some((item) => item.turnOpen))) {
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
  return { query, queryKey, principal, byId, provisional, firstPageStartedAt: firstPageStart(data) };
}

export function ConversationBrowser({ conversationID, directory, onSelect }: ConversationBrowserProps) {
  const { query, queryKey, principal, byId, provisional } = directory;
  const { dataUpdatedAt } = query;
  const { locale } = useLocale();
  const m = useMessages();
  const queryClient = useQueryClient();
  const remote = useMemo(() => {
    const today = new Date(dataUpdatedAt).toDateString();
    const clock = new Intl.DateTimeFormat(locale, { timeStyle: 'short' });
    const date = new Intl.DateTimeFormat(locale, { dateStyle: 'short' });
    return Array.from(byId.values(), (item) => {
      const updated = timestampToDate(item.updatedAt ?? item.createdAt);
      const time = updated && (updated.toDateString() === today ? clock : date).format(updated);
      return { item, updated, time };
    });
  }, [byId, dataUpdatedAt, locale]);

  const local = [];
  for (const [conversationId, { preview }] of provisional) {
    if (byId.has(conversationId) || !preview.trim()) continue;
    const item = { conversationId, preview, turnOpen: false, waiting: false };
    local.push({ item, updated: undefined, time: undefined });
  }
  const rows = [...local, ...remote];
  const refresh = () => void query.refetch({ cancelRefetch: false });
  const loadMore = () => void query.fetchNextPage({ cancelRefetch: false });
  const invalidToken = query.isError && isInvalidPageTokenError(query.error);
  const refreshFailed = query.isRefetchError && !invalidToken;

  return (
    <section className="min-w-0 pt-2 pb-1" aria-label={m.chat_history_title()}>
      <div className="flex items-center justify-between gap-2 pr-1 pl-2.5">
        <h2 className="truncate text-xs font-medium text-ink-3">{m.chat_history_title()}</h2>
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
        {rows.map(({ item, updated, time }) => {
          const selected = item.conversationId === conversationID;
          return (
            <li key={item.conversationId}>
              <button
                type="button"
                aria-current={selected ? 'true' : undefined}
                className={cn(
                  'flex h-9 w-full min-w-0 cursor-pointer items-center gap-2 rounded-item px-2.5 text-left text-[14px] outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset max-md:h-11',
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
                  {item.preview.trim() || item.conversationId}
                </span>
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
            </li>
          );
        })}
      </ul>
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
