import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  ChatPositionSchema,
  ChatWorkGroupSchema,
  type ChatPosition,
  type GetChatWorkResponse,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { WorkGroupView } from './ChatWork';
import { chatClient } from './chatHistory';

const session = { tenantId: 'tenant', userId: 'user', conversationId: 'conversation', resume: true };

function pos(partIndex: number, commitIndex = 7n): ChatPosition {
  return create(ChatPositionSchema, { commitIndex, partIndex });
}

function page(label: string, position: ChatPosition, nextFirst?: ChatPosition) {
  return create(AgentChatService.method.getChatWork.output, {
    items: [{ pos: position, content: { case: 'progress', value: label } }],
    nextFirst,
  });
}

function deferredPage() {
  let finish!: (value: GetChatWorkResponse) => void;
  const pending = new Promise<GetChatWorkResponse>((resolve) => {
    finish = resolve;
  });
  return { pending, finish };
}

function mockWork() {
  return vi.spyOn(chatClient, 'getChatWork').mockRejectedValue(new Error('Unexpected work request'));
}

function openGroup(last: ChatPosition) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  function view(end: ChatPosition, revertClock = 1n, first = pos(0), conversationId = session.conversationId) {
    const group = create(ChatWorkGroupSchema, {
      first,
      last: end,
      progressCount: BigInt(end.partIndex - first.partIndex + 1),
    });
    return (
      <QueryClientProvider client={client}>
        <WorkGroupView session={{ ...session, conversationId }} group={group} revertClock={revertClock} active />
      </QueryClientProvider>
    );
  }
  const { rerender } = render(view(last));
  fireEvent.click(screen.getByRole('button', { name: /Tools and progress/ }));
  return (...args: Parameters<typeof view>) => rerender(view(...args));
}

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
});

afterEach(() => {
  cleanup();
  setActiveTenantId(null);
  vi.restoreAllMocks();
});

it('keeps read pages and follows consecutive extensions from each completed range', async () => {
  const { pending, finish } = deferredPage();
  const read = mockWork()
    .mockResolvedValueOnce(page('first', pos(0), pos(1)))
    .mockResolvedValueOnce(page('second', pos(1)))
    .mockReturnValueOnce(pending)
    .mockResolvedValueOnce(page('fourth', pos(3, 8n)));
  const update = openGroup(pos(1));
  fireEvent.click(await screen.findByRole('button', { name: 'Load more steps' }));
  await screen.findByText('second');
  update(pos(2));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(3));
  update(pos(3, 8n));
  expect(screen.getByText('first')).toBeTruthy();
  expect(screen.getByText('second')).toBeTruthy();
  await act(async () => finish(page('third', pos(2))));
  await screen.findByText('fourth');
  expect(screen.getAllByText(/^(first|second|third|fourth)$/).map((row) => row.textContent)).toEqual([
    'first',
    'second',
    'third',
    'fourth',
  ]);
  expect(read.mock.calls.map(([{ first, last }]) => [first, last])).toEqual([
    [pos(0), pos(1)],
    [pos(1), pos(1)],
    [pos(2), pos(2)],
    [pos(3), pos(3, 8n)],
  ]);
});

it('uses the first unread position before following an extended tail', async () => {
  const read = mockWork()
    .mockResolvedValueOnce(page('first', pos(0), pos(1)))
    .mockResolvedValueOnce(page('second', pos(1), pos(2)))
    .mockResolvedValueOnce(page('third', pos(2)));
  const update = openGroup(pos(1));
  await screen.findByText('first');
  update(pos(2));
  expect(read).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await screen.findByText('second');
  expect(read.mock.calls[1][0]).toMatchObject({ first: pos(1), last: pos(2) });
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await screen.findByText('third');
  expect(screen.queryByRole('button', { name: 'Load more steps' })).toBeNull();
  update(pos(1));
  expect(screen.queryByText('third')).toBeNull();
  expect(screen.getByText('second')).toBeTruthy();
});

it('isolates a late tail response from a new revision and a different group', async () => {
  const { pending, finish } = deferredPage();
  const read = mockWork()
    .mockResolvedValueOnce(page('old', pos(0)))
    .mockReturnValueOnce(pending)
    .mockResolvedValueOnce(page('revised', pos(0)))
    .mockResolvedValueOnce(page('new group', pos(1)));
  const update = openGroup(pos(0));
  await screen.findByText('old');
  update(pos(1));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  update(pos(0), 2n);
  await screen.findByText('revised');
  await act(async () => finish(page('late', pos(1))));
  expect(screen.queryByText(/^(old|late)$/)).toBeNull();
  expect(read.mock.calls[2][0]).toMatchObject({ expectedRevertClock: 2n, first: pos(0), last: pos(0) });
  update(pos(1), 2n, pos(1));
  await screen.findByText('new group');
  expect(screen.queryByText('revised')).toBeNull();
});

it('does not reuse an expanded range after switching conversations at the same position', async () => {
  const { pending, finish } = deferredPage();
  const read = mockWork()
    .mockReturnValueOnce(pending)
    .mockResolvedValueOnce(page('selected', pos(0)));
  const update = openGroup(pos(0));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(1));
  update(pos(0), 1n, pos(0), 'other');
  await screen.findByText('selected');
  expect(read.mock.calls[0][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[1][0].conversationId).toBe('other');
  await act(async () => finish(page('late', pos(0))));
  expect(screen.queryByText('late')).toBeNull();
  expect(screen.getByText('selected')).toBeTruthy();
});
