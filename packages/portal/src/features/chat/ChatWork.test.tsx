import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  ChatPositionSchema,
  ChatToolSchema,
  ChatWorkGroupSchema,
  type ChatPosition,
  type GetChatWorkResponse,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ToolRow, WorkGroupView } from './ChatWork';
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

const executionId = 'exec_01h455vb4pex5vsknk084sn02q';

it.each([
  ['registered', 'Registered'],
  ['start_unconfirmed', 'Start unconfirmed'],
  ['running', 'Start confirmed, no result yet'],
  ['outcome_unknown', 'Result unknown'],
  ['lost', 'Result unknown'],
])('shows %s without inferring exit or exposing command data', (phase, expected) => {
  const tool = create(ChatToolSchema, {
    name: 'start_execution',
    argumentsJson: JSON.stringify({ cmd: 'private command', name: 'private name' }),
    resultJson: JSON.stringify({
      execution_id: executionId,
      phase,
      exit_code: 0,
      signal: 'SIGTERM',
      output: 'private output',
    }),
    isError: phase === 'outcome_unknown',
  });
  const { container } = render(<ToolRow tool={tool} />);
  expect(screen.getByText('Run command')).toBeTruthy();
  expect(screen.getByText(executionId)).toBeTruthy();
  expect(screen.getByText(expected)).toBeTruthy();
  expect(container.innerHTML).not.toMatch(/private|SIGTERM|exited|success|finished/i);
});

it('keeps the execution ID while waiting and distinguishes timeout and stop requests from a confirmed result', () => {
  const tool = create(ChatToolSchema, {
    name: 'await_event',
    argumentsJson: JSON.stringify({ execution_id: executionId, yield_time_ms: 3000 }),
  });
  const { container, rerender } = render(<ToolRow tool={tool} />);
  expect(screen.getByText('Wait for execution result')).toBeTruthy();
  expect(screen.getByText(executionId)).toBeTruthy();
  const report = { execution_id: executionId, phase: 'running', timed_out: true, kill_requested: true };
  rerender(<ToolRow tool={{ ...tool, resultJson: JSON.stringify(report) }} />);
  expect(screen.getByText('Wait timed out')).toBeTruthy();
  expect(screen.getByText('Stop requested')).toBeTruthy();
  expect(screen.getByText('Start confirmed, no result yet')).toBeTruthy();
  expect(container.textContent).not.toMatch(/exited|finished|stopped/i);
  const finished = {
    execution_id: executionId,
    phase: 'finished',
    exit_code: 143,
    signal: 'SIGTERM',
    error: 'private diagnostic',
  };
  rerender(<ToolRow tool={{ ...tool, isError: true, resultJson: JSON.stringify(finished) }} />);
  expect(screen.getByText(/Process exited with code 143/)).toBeTruthy();
  expect(screen.getByText(/Terminated by SIGTERM/)).toBeTruthy();
  expect(container.innerHTML).not.toMatch(/private|timed out|Stop requested/);
});

it.each([
  [{ phase: 'finished', exit_code: 0 }, false, 'Process exited with code 0.'],
  [{ phase: 'finished' }, true, 'Finished'],
  [{ error: 'private diagnostic' }, true, 'Tool error'],
  ['Tool execution cancelled.', true, 'Cancelled'],
])('uses only reported execution facts for %j', (result, isError, status) => {
  const tool = create(ChatToolSchema, {
    name: 'start_execution',
    argumentsJson: 'private input',
    resultJson: JSON.stringify(result),
    isError,
  });
  const { container } = render(<ToolRow tool={tool} />);
  expect(screen.getByText(status)).toBeTruthy();
  expect(container.innerHTML).not.toMatch(/private|success/i);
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

const pastDeadline = { seconds: 1_700_000_000n, nanos: 0 };

it.each([
  { args: { message: 'approval', events: ['current'] }, detail: 'approval', timeoutAt: pastDeadline },
  { args: { events: ['current'], event_ids: ['legacy'] }, detail: 'current', timeoutAt: undefined },
  { args: { event_ids: ['legacy'] }, detail: 'legacy', timeoutAt: undefined },
])('wait projection: pending $detail uses only the server deadline', ({ args, detail, timeoutAt }) => {
  const m = getMessages('en-US');
  const tool = create(ChatToolSchema, {
    name: 'await_event',
    argumentsJson: JSON.stringify({ ...args, timeout: 60 }),
    timeoutAt,
  });
  const { container } = render(<ToolRow tool={tool} />);
  expect(container.querySelector('summary')?.textContent).toBe(
    `${m.chat_turn_wait()}${detail}${m.chat_turn_waiting()}`,
  );
  expect(!!screen.queryByText(m.chat_turn_waitDeadline())).toBe(!!timeoutAt);
  const deadlines = Array.from(container.querySelectorAll('time'), (time) => [time.dateTime, time.textContent]);
  expect(deadlines).toEqual(timeoutAt ? [['2023-11-14T22:13:20.000Z', formatDateTime(tool.timeoutAt, 'en-US')]] : []);
});

it.each([
  { locale: 'en-US' as const, script: /[A-Za-z]/ },
  { locale: 'zh-CN' as const, script: /[\u4e00-\u9fff]/ },
  { locale: 'ja-JP' as const, script: /[\u3040-\u30ff]/ },
])('wait projection: settled summaries expose only localized outcomes in $locale', ({ locale, script }) => {
  setActiveLocale(locale);
  const m = getMessages(locale);
  const user = m.chat_turn_waitInterrupted();
  const sibling = m.chat_turn_waitSiblingTriggered();
  expect(user).toMatch(script);
  expect(sibling).toMatch(script);
  const outcomes = [
    {
      result: { status: 'event_occurred', event_id: 'event-id', payload: { value: 'private' } },
      label: m.chat_turn_waitOccurred(),
    },
    { result: { status: 'timed_out' }, label: m.chat_turn_waitExpired() },
    { result: { status: 'interrupted', reason: 'user_input' }, label: user },
    { result: { status: 'interrupted', reason: 'sibling_event_triggered' }, label: sibling },
    { result: { status: 'interrupted', reason: 'unknown' }, label: m.chat_turn_result() },
  ];
  expect(new Set(outcomes.map(({ label }) => label)).size).toBe(outcomes.length);
  for (const { result, label } of outcomes) {
    const receipt = { ...result, events: ['event-id'], timestamp: '2026-12-26T00:00:05Z', message: 'raw result' };
    const tool = create(ChatToolSchema, {
      name: 'await_event',
      argumentsJson: JSON.stringify({ message: 'approval', events: ['event-id'] }),
      resultJson: JSON.stringify(receipt),
      timeoutAt: pastDeadline,
    });
    const { container, unmount } = render(<ToolRow tool={tool} />);
    expect(container.querySelector('summary')?.textContent).toBe(`${m.chat_turn_wait()}approval${label}`);
    expect(container.querySelector('details')?.open).toBe(false);
    expect(container.querySelector('time')).toBeNull();
    expect(screen.queryByText(m.chat_turn_waitDeadline())).toBeNull();
    expect(JSON.parse(screen.getByText(/"timestamp"/).textContent ?? '')).toEqual(receipt);
    unmount();
  }
});
