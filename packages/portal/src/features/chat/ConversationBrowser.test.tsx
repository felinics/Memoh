import { create } from '@bufbuild/protobuf';
import {
  AgentObservationService,
  ConversationSummarySchema,
  SESSION_ACTIVITY_HEADER,
  SESSION_ACTIVITY_PASSIVE,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ConversationBrowser, useConversationDirectory } from './ConversationBrowser';
import { chatConversationsKey, directoryRefreshInterval, firstSendWindow, type DirectoryItem } from './chatHistory';

const session = { tenantId: 'tenant', userId: 'user', conversationId: 'running', resume: true };
const running = create(ConversationSummarySchema, { conversationId: 'running', turnOpen: true });
const parked = create(ConversationSummarySchema, { conversationId: 'parked', waiting: true });
const idle = create(ConversationSummarySchema, { conversationId: 'idle' });

function renderDirectory(items: DirectoryItem[], visible: boolean, until = 0) {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: 0 } } });
  const queryKey = chatConversationsKey(session);
  client.setQueryData(queryKey, { pages: [{ items, nextPageToken: '', startedAt: 1 }], pageParams: [''] });
  const provisional = new Map([['local', { preview: 'draft' }]]);
  function Harness() {
    const directory = useConversationDirectory(session, visible, until, provisional);
    return <ConversationBrowser conversationID={session.conversationId} directory={directory} onSelect={() => {}} />;
  }
  render(
    <QueryClientProvider client={client}>
      <Harness />
    </QueryClientProvider>,
  );
  const query = client.getQueryCache().find({ queryKey });
  if (!query) throw new Error('Missing conversation directory');
  return query;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  setActiveTenantId(null);
});

it('wait projection: each conversation has only its own activity indicator', () => {
  renderDirectory([running, parked, idle], true);
  expect(screen.getByTitle('Active').closest('button')).toBe(screen.getByText('running').closest('button'));
  expect(screen.getByTitle('Waiting').closest('button')).toBe(screen.getByText('parked').closest('button'));
  for (const label of ['idle', 'draft']) expect(screen.getByText(label).closest('button')?.textContent).toBe(label);
});

it.each([
  { items: [parked, running], visible: true, until: 0, interval: directoryRefreshInterval },
  { items: [parked], visible: true, until: 0, interval: 4 * directoryRefreshInterval },
  { items: [idle], visible: true, until: 0, interval: false },
  { items: [parked], visible: false, until: 0, interval: false },
  { items: [parked], visible: false, until: firstSendWindow, interval: directoryRefreshInterval },
])(
  'wait projection: directory refresh priority ($visible, $until, $interval)',
  async ({ items, visible, until, interval }) => {
    vi.useFakeTimers();
    const list = vi
      .spyOn(observationClient, 'listConversations')
      .mockResolvedValue(create(AgentObservationService.method.listConversations.output, { items }));
    const query = renderDirectory(items, visible, until);
    expect(query.isActive()).toBe(visible || until > 0);
    const delay = typeof interval === 'number' ? interval : 4 * directoryRefreshInterval;
    await act(() => vi.advanceTimersByTimeAsync(delay - 1));
    expect(list).not.toHaveBeenCalled();
    await act(() => vi.advanceTimersByTimeAsync(1));
    const activity = list.mock.calls.map(([, options]) => new Headers(options?.headers).get(SESSION_ACTIVITY_HEADER));
    expect(activity).toEqual(interval ? [SESSION_ACTIVITY_PASSIVE] : []);
  },
);

it('expands sidebar subagents, loads 51+ children across pages, retries append failure, and keeps selection', async () => {
  const onSelect = vi.fn<(id: string) => void>();
  const parent = create(ConversationSummarySchema, {
    conversationId: 'running',
    title: 'parent-session',
    childCount: 51,
  });
  const firstPage = Array.from({ length: 50 }, (_, i) =>
    create(ConversationSummarySchema, {
      conversationId: `child-${i + 1}`,
      title: `subagent-${i + 1}`,
      sessionType: 'subagent',
      parentConversationId: 'running',
    }),
  );
  const secondPage = [
    create(ConversationSummarySchema, {
      conversationId: 'child-51',
      title: 'subagent-51',
      sessionType: 'subagent',
      parentConversationId: 'running',
    }),
  ];
  const listSpy = vi
    .spyOn(observationClient, 'listConversations')
    .mockResolvedValueOnce(
      create(AgentObservationService.method.listConversations.output, {
        items: firstPage,
        nextPageToken: 'page-2',
      }),
    )
    .mockRejectedValueOnce(new Error('temporary failure'))
    .mockResolvedValueOnce(
      create(AgentObservationService.method.listConversations.output, {
        items: secondPage,
        nextPageToken: '',
      }),
    );

  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: 0, retry: false } } });
  const queryKey = chatConversationsKey(session, true);
  client.setQueryData(queryKey, { pages: [{ items: [parent], nextPageToken: '', startedAt: 1 }], pageParams: [''] });
  function Harness() {
    const directory = useConversationDirectory(session, true, 0, new Map(), true);
    return <ConversationBrowser conversationID="running" directory={directory} onSelect={onSelect} />;
  }
  render(
    <QueryClientProvider client={client}>
      <Harness />
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('button', { name: 'Toggle subagents' }));
  await waitFor(() => expect(screen.getByText('subagent-50')).toBeTruthy());
  expect(listSpy.mock.calls[0][0]).toEqual({
    parentConversationId: 'running',
    pageSize: 50,
    includeArchived: true,
  });

  fireEvent.click(screen.getByRole('button', { name: 'Load more subagents' }));
  await waitFor(() => expect(screen.getByText('Failed to load more subagents.')).toBeTruthy());
  expect(screen.getByText('subagent-1')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(screen.getByText('subagent-51')).toBeTruthy());
  expect(onSelect).not.toHaveBeenCalled();
  expect(listSpy.mock.calls[2][0]).toEqual({
    parentConversationId: 'running',
    pageSize: 50,
    pageToken: 'page-2',
    includeArchived: true,
  });
});
