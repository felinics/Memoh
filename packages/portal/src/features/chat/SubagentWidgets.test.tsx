import { create } from '@bufbuild/protobuf';
import {
  AgentObservationService,
  ChatItemSchema,
  ChatOutcome,
  ChatPositionSchema,
  ChatSubagentEventKind,
  ChatSubagentEventSchema,
  ConversationSummarySchema,
  SESSION_ACTIVITY_HEADER,
  SESSION_ACTIVITY_PASSIVE,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatTranscript } from './ChatTranscript';
import { SubagentStatusBadge, SubagentStrip, useSubagentChildren } from './SubagentWidgets';
import { savedRows } from './chatTurn';

const session = { tenantId: 'tenant-1', userId: 'user-1', conversationId: 'conv-parent', resume: true };

function makeChild(
  index: number,
  overrides: Partial<{ turnOpen: boolean; waiting: boolean; hasPendingAsk: boolean }> = {},
) {
  return create(ConversationSummarySchema, {
    conversationId: `conv-child-${index}`,
    title: `child-${index}`,
    sessionType: 'subagent',
    parentConversationId: session.conversationId,
    ...overrides,
  });
}

function createWrapper(client: QueryClient) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return <QueryClientProvider client={client}>{children}</QueryClientProvider>;
  };
}

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    const h = this.getAttribute('role') === 'log' ? 4000 : 40;
    return { x: 0, y: 0, width: 800, height: h, top: 0, left: 0, bottom: h, right: 800, toJSON: () => ({}) };
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  setActiveTenantId(null);
});

describe('SubagentWidgets', () => {
  it('renders distinct status badges for subagent states', () => {
    const { rerender } = render(
      <SubagentStatusBadge
        item={{ turnOpen: true, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.UNSPECIFIED }}
      />,
    );
    expect(screen.getByText('Running')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: true, hasPendingAsk: true, latestOutcome: ChatOutcome.UNSPECIFIED }}
      />,
    );
    expect(screen.getByText('Needs parent reply')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.SUCCESS }}
      />,
    );
    expect(screen.getByText('Completed')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.FAILED }}
      />,
    );
    expect(screen.getByText('Failed')).toBeTruthy();
  });

  it('navigates when clicking a child in SubagentStrip and SubagentEventRow', () => {
    const onSelect = vi.fn<(conversationId: string) => void>();
    const child = create(ConversationSummarySchema, {
      conversationId: 'conv-child-1',
      title: 'security-audit',
      turnOpen: true,
      sessionType: 'subagent',
      parentConversationId: 'conv-parent',
    });
    render(<SubagentStrip items={[child]} onSelect={onSelect} />);
    fireEvent.click(screen.getByText('security-audit'));
    expect(onSelect).toHaveBeenCalledWith('conv-child-1');

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const rows = savedRows([
      create(ChatItemSchema, {
        pos: create(ChatPositionSchema, { commitIndex: 1n, partIndex: 0 }),
        content: {
          case: 'subagentEvent',
          value: create(ChatSubagentEventSchema, {
            kind: ChatSubagentEventKind.COMPLETED,
            subagentId: 'asess_child_1',
            childConversationId: 'conv-child-1',
            childName: 'security-audit',
            summary: 'All checks passed',
          }),
        },
      }),
    ]);
    render(
      <QueryClientProvider client={client}>
        <ChatTranscript
          session={session}
          revertClock={0n}
          headCommitIndex={1n}
          stableItems={rows}
          tailItems={[]}
          readOnly={false}
          sentVersion={0}
          onWorkConflict={() => {}}
          loadingOlder={false}
          onSelectConversation={onSelect}
        />
      </QueryClientProvider>,
    );
    fireEvent.click(screen.getByText('View subagent'));
    expect(onSelect).toHaveBeenCalledTimes(2);
    expect(onSelect).toHaveBeenLastCalledWith('conv-child-1');
  });

  it('renders accurate count labels, load-more button, and append retry without switching conversations', () => {
    const onSelect = vi.fn<(conversationId: string) => void>();
    const onLoadMore = vi.fn<() => void>();
    const items = [makeChild(1), makeChild(2)];

    const { rerender } = render(
      <SubagentStrip items={items} hasNextPage onLoadMore={onLoadMore} onSelect={onSelect} />,
    );
    expect(screen.getByText('Subagents (2 loaded)')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Load more subagents' }));
    expect(onLoadMore).toHaveBeenCalledTimes(1);
    expect(onSelect).not.toHaveBeenCalled();

    rerender(
      <SubagentStrip
        items={items}
        totalCount={51}
        hasNextPage
        isFetchingNextPage
        onLoadMore={onLoadMore}
        onSelect={onSelect}
      />,
    );
    expect(screen.getByText('Subagents (51)')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Load more subagents' }).hasAttribute('disabled')).toBe(true);

    rerender(
      <SubagentStrip items={items} hasNextPage isFetchNextPageError onLoadMore={onLoadMore} onSelect={onSelect} />,
    );
    expect(screen.getByText('Failed to load more subagents.')).toBeTruthy();
    expect(screen.getByText('child-1')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onLoadMore).toHaveBeenCalledTimes(2);
    expect(onSelect).not.toHaveBeenCalled();
  });

  it('paginates 51+ children passively, deduplicates, stops on duplicate token, and retains pages on append error', async () => {
    const page1 = Array.from({ length: 50 }, (_, i) => makeChild(i + 1));
    const page2 = [makeChild(50), makeChild(51)];
    const listSpy = vi
      .spyOn(observationClient, 'listConversations')
      .mockResolvedValueOnce(
        create(AgentObservationService.method.listConversations.output, {
          items: page1,
          nextPageToken: 'tok-2',
        }),
      )
      .mockRejectedValueOnce(new Error('network flap'))
      .mockResolvedValueOnce(
        create(AgentObservationService.method.listConversations.output, {
          items: page2,
          nextPageToken: 'tok-2',
        }),
      );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const { result } = renderHook(() => useSubagentChildren(session, session.conversationId, true, true), {
      wrapper: createWrapper(client),
    });

    await waitFor(() => expect(result.current.items).toHaveLength(50));
    expect(result.current.hasNextPage).toBe(true);
    expect(listSpy.mock.calls[0][0]).toEqual({
      parentConversationId: session.conversationId,
      pageSize: 50,
      includeArchived: true,
    });
    expect(new Headers(listSpy.mock.calls[0][1]?.headers).get(SESSION_ACTIVITY_HEADER)).toBe(SESSION_ACTIVITY_PASSIVE);

    await act(async () => {
      await result.current.fetchNextPage();
    });
    // Wait for TanStack Query's scheduled notification (setTimeout 0) to flush into React state.
    await waitFor(() => expect(result.current.isFetchNextPageError).toBe(true));
    expect(result.current.items).toHaveLength(50);

    await act(async () => {
      await result.current.fetchNextPage();
    });
    await waitFor(() => expect(result.current.items).toHaveLength(51));
    expect(result.current.items[50].conversationId).toBe('conv-child-51');
    expect(result.current.hasNextPage).toBe(false);
    expect(listSpy.mock.calls[2][0]).toEqual({
      parentConversationId: session.conversationId,
      pageSize: 50,
      pageToken: 'tok-2',
      includeArchived: true,
    });
  });

  it.each([
    { label: 'active child', items: [makeChild(1, { turnOpen: true })], interval: 4_000 },
    { label: 'pending ask child', items: [makeChild(1, { hasPendingAsk: true })], interval: 4_000 },
    { label: 'waiting child', items: [makeChild(1, { waiting: true })], interval: 15_000 },
    { label: 'idle child', items: [makeChild(1)], interval: 30_000 },
    { label: 'empty list', items: [], interval: 30_000 },
  ])('polls according to child state ($label)', async ({ items, interval }) => {
    vi.useFakeTimers();
    const listSpy = vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, {
        items,
        nextPageToken: '',
      }),
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const { result } = renderHook(() => useSubagentChildren(session, session.conversationId, true), {
      wrapper: createWrapper(client),
    });

    // Flush the initial query notification at t=0 without advancing into Query's 4s staleTime timer.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(result.current.isSuccess).toBe(true);
    expect(listSpy).toHaveBeenCalledTimes(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(interval - 1);
    });
    expect(listSpy).toHaveBeenCalledTimes(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(listSpy).toHaveBeenCalledTimes(2);
    expect(new Headers(listSpy.mock.calls[1][1]?.headers).get(SESSION_ACTIVITY_HEADER)).toBe(SESSION_ACTIVITY_PASSIVE);
  });
});
