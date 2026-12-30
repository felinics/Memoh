import { ChatOutcome, withPassiveSessionActivity } from '@memoh/api-sdk';
import { Button, cn } from '@memoh/ui';
import { focusManager, useInfiniteQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, Bot, Clock, GitBranch, HelpCircle } from 'lucide-react';
import { useEffect, useEffectEvent, useMemo } from 'react';
import { observationClient } from '#shared/api/clients';
import { useMessages } from '#shared/i18n';
import { chatSubagentsKey, currentTenant, directoryHead, readForTenant, type DirectoryItem } from './chatHistory';

type Principal = { tenantId: string; userId: string };

const subagentActivePollMs = 4_000;
const subagentWaitingPollMs = 15_000;
const subagentIdlePollMs = 30_000;

function isDocumentVisible() {
  return typeof document === 'undefined' || document.visibilityState !== 'hidden';
}

export function useSubagentChildren(
  principal: Principal,
  parentConversationId: string,
  enabled: boolean,
  includeArchived = false,
) {
  const { tenantId, userId } = principal;
  const scope = useMemo(() => ({ tenantId, userId }), [tenantId, userId]);
  const queryKey = useMemo(
    () => chatSubagentsKey(scope, parentConversationId, includeArchived),
    [scope, parentConversationId, includeArchived],
  );
  const client = useQueryClient();
  const active = enabled && !!tenantId && !!userId && !!parentConversationId;
  const query = useInfiniteQuery({
    queryKey,
    enabled: active,
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) =>
      readForTenant(scope, signal, async (options) => {
        const { refresh } = directoryHead(client, queryKey);
        const res = await observationClient.listConversations(
          {
            parentConversationId,
            pageSize: 50,
            ...(pageParam ? { pageToken: pageParam } : {}),
            ...(includeArchived ? { includeArchived: true } : {}),
          },
          withPassiveSessionActivity(options),
        );
        return { items: res.items, nextPageToken: res.nextPageToken, refresh };
      }),
    getNextPageParam: (last, _pages, _token, tokens) =>
      last.nextPageToken && !tokens.includes(last.nextPageToken) ? last.nextPageToken : undefined,
    staleTime: subagentActivePollMs,
  });
  const items = useMemo(() => {
    const seen = new Set<string>();
    const merged: DirectoryItem[] = [];
    for (const page of query.data?.pages ?? []) {
      for (const item of page.items) {
        if (seen.has(item.conversationId)) continue;
        seen.add(item.conversationId);
        merged.push(item);
      }
    }
    return merged;
  }, [query.data]);
  const { data, isSuccess, fetchStatus } = query;
  const entry = directoryHead(client, queryKey).query;
  const poll = useEffectEvent(() => {
    if (!active || !focusManager.isFocused() || !isDocumentVisible() || !currentTenant(scope)) return;
    if (entry?.state.fetchStatus !== 'idle' || directoryHead(client, queryKey).query !== entry) return;
    void query.refetch({ cancelRefetch: false });
  });
  useEffect(() => {
    if (!active || !entry || !isSuccess || fetchStatus !== 'idle' || !data || !currentTenant(scope)) {
      return undefined;
    }
    const head = directoryHead(client, queryKey);
    const { state } = entry;
    if (entry !== head.query || state.data !== data || state.status !== 'success' || state.fetchStatus !== 'idle') {
      return undefined;
    }
    if (head.pending) {
      void client.invalidateQueries({ queryKey, exact: true }, { cancelRefetch: false });
      return undefined;
    }
    let base = subagentIdlePollMs;
    if (items.some((item) => item.turnOpen || item.hasPendingAsk)) {
      base = subagentActivePollMs;
    } else if (items.some((item) => item.waiting)) {
      base = subagentWaitingPollMs;
    }
    const delay = base * Math.max(1, data.pages.length);
    const timer = setInterval(poll, delay);
    return () => clearInterval(timer);
  }, [active, client, data, entry, fetchStatus, isSuccess, items, queryKey, scope]);
  return { ...query, items };
}

export function SubagentStatusBadge({
  item,
}: {
  item: Pick<DirectoryItem, 'turnOpen' | 'waiting' | 'hasPendingAsk' | 'latestOutcome'>;
}) {
  const m = useMessages();
  if (item.hasPendingAsk) {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-warning/15 px-1.5 py-0.5 text-[11px] font-medium text-warning">
        <HelpCircle size={10} aria-hidden="true" />
        {m.chat_subagent_statusAsking()}
      </span>
    );
  }
  if (item.turnOpen) {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-accent/15 px-1.5 py-0.5 text-[11px] font-medium text-accent">
        <span className="size-1.5 rounded-full bg-accent" aria-hidden="true" />
        {m.chat_subagent_statusRunning()}
      </span>
    );
  }
  if (item.waiting) {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-hover px-1.5 py-0.5 text-[11px] font-medium text-ink-3">
        <Clock size={10} aria-hidden="true" />
        {m.chat_subagent_statusWaiting()}
      </span>
    );
  }
  if (item.latestOutcome === ChatOutcome.SUCCESS) {
    return (
      <span className="inline-flex shrink-0 items-center rounded-full bg-success/15 px-1.5 py-0.5 text-[11px] font-medium text-success">
        {m.chat_subagent_statusCompleted()}
      </span>
    );
  }
  if (item.latestOutcome !== ChatOutcome.UNSPECIFIED) {
    return (
      <span className="inline-flex shrink-0 items-center rounded-full bg-danger/10 px-1.5 py-0.5 text-[11px] font-medium text-danger">
        {m.chat_subagent_statusFailed()}
      </span>
    );
  }
  return (
    <span className="inline-flex shrink-0 items-center rounded-full bg-hover px-1.5 py-0.5 text-[11px] text-ink-3">
      {m.chat_subagent_statusIdle()}
    </span>
  );
}

export interface SubagentStripProps {
  items: readonly DirectoryItem[];
  onSelect: (conversationId: string) => void;
  totalCount?: number;
  hasNextPage?: boolean;
  isFetchingNextPage?: boolean;
  isFetchNextPageError?: boolean;
  onLoadMore?: () => void;
}

export function SubagentStrip({
  items,
  onSelect,
  totalCount,
  hasNextPage = false,
  isFetchingNextPage = false,
  isFetchNextPageError = false,
  onLoadMore,
}: SubagentStripProps) {
  const m = useMessages();
  if (!items.length && !hasNextPage && !isFetchNextPageError) return null;
  const countLabel =
    totalCount !== undefined
      ? m.chat_subagent_listLabel({ count: totalCount.toString() })
      : hasNextPage
        ? m.chat_subagent_loadedLabel({ count: items.length.toString() })
        : m.chat_subagent_listLabel({ count: items.length.toString() });
  return (
    <div
      data-testid="subagent-strip"
      className="flex shrink-0 flex-wrap items-center gap-1.5 border-b border-border/60 bg-surface/40 px-4 py-2 sm:px-6"
    >
      <span className="inline-flex items-center gap-1 text-[12px] font-medium text-ink-3">
        <GitBranch size={12} aria-hidden="true" />
        {countLabel}
      </span>
      {items.map((child) => {
        const label = child.title?.trim() || child.preview?.trim() || child.conversationId.slice(0, 8);
        return (
          <button
            key={child.conversationId}
            type="button"
            onClick={() => onSelect(child.conversationId)}
            className={cn(
              'inline-flex max-w-[240px] cursor-pointer items-center gap-1.5 rounded-full border border-border/70 bg-page px-2.5 py-1 text-[12px] text-ink transition-colors hover:border-accent/50 hover:bg-hover',
            )}
          >
            <Bot size={12} className="shrink-0 text-ink-3" aria-hidden="true" />
            <span dir="auto" className="truncate font-medium">
              {label}
            </span>
            <SubagentStatusBadge item={child} />
            <ArrowUpRight size={11} className="shrink-0 text-ink-3" aria-hidden="true" />
          </button>
        );
      })}
      {isFetchNextPageError && onLoadMore ? (
        <span className="inline-flex items-center gap-1 text-[12px] text-danger" role="alert">
          <span>{m.chat_subagent_loadMoreFailed()}</span>
          <Button type="button" size="xs" variant="ghost" disabled={isFetchingNextPage} onClick={onLoadMore}>
            {m.common_retry()}
          </Button>
        </span>
      ) : hasNextPage && onLoadMore ? (
        <Button
          type="button"
          size="xs"
          variant="ghost"
          disabled={isFetchingNextPage}
          loading={isFetchingNextPage}
          onClick={onLoadMore}
        >
          {m.chat_subagent_loadMore()}
        </Button>
      ) : null}
    </div>
  );
}
