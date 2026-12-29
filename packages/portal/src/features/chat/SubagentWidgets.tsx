import { ChatOutcome, withPassiveSessionActivity } from '@memoh/api-sdk';
import { cn } from '@memoh/ui';
import { useQuery } from '@tanstack/react-query';
import { ArrowUpRight, Bot, Clock, GitBranch, HelpCircle } from 'lucide-react';
import { observationClient } from '#shared/api/clients';
import { useMessages } from '#shared/i18n';
import { chatSubagentsKey, readForTenant, type DirectoryItem } from './chatHistory';

type Principal = { tenantId: string; userId: string };

export function useSubagentChildren(principal: Principal, parentConversationId: string, enabled: boolean) {
  const queryKey = chatSubagentsKey(principal, parentConversationId);
  return useQuery({
    queryKey,
    enabled: enabled && !!principal.tenantId && !!principal.userId && !!parentConversationId,
    queryFn: ({ signal }) =>
      readForTenant(principal, signal, async (options) => {
        const res = await observationClient.listConversations(
          { parentConversationId, pageSize: 50 },
          withPassiveSessionActivity(options),
        );
        return res.items;
      }),
    refetchInterval: (query) => {
      const items = query.state.data;
      if (!items?.length) return false;
      if (items.some((item) => item.turnOpen || item.hasPendingAsk)) return 4_000;
      if (items.some((item) => item.waiting)) return 15_000;
      return false;
    },
    staleTime: 4_000,
  });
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

export function SubagentStrip({
  items,
  onSelect,
}: {
  items: readonly DirectoryItem[];
  onSelect: (conversationId: string) => void;
}) {
  const m = useMessages();
  if (!items.length) return null;
  return (
    <div
      data-testid="subagent-strip"
      className="flex shrink-0 flex-wrap items-center gap-1.5 border-b border-border/60 bg-surface/40 px-4 py-2 sm:px-6"
    >
      <span className="inline-flex items-center gap-1 text-[12px] font-medium text-ink-3">
        <GitBranch size={12} aria-hidden="true" />
        {m.chat_subagent_listLabel({ count: items.length.toString() })}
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
    </div>
  );
}
