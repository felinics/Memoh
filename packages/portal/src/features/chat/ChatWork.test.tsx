import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  ChatItemSchema,
  ChatPositionSchema,
  ChatToolSchema,
  ChatWorkGroupSchema,
  type ChatTool,
  type ChatPosition,
  type ChatWorkGroup,
  type GetChatWorkResponse,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { WorkRow } from './ChatWork';
import { useWorkRows } from './chatBranches';
import { chatClient } from './chatHistory';
import { savedRows } from './chatTurn';

const session = { tenantId: 'tenant', userId: 'user', conversationId: 'conversation', resume: true };

function ToolRow({ tool }: { tool: ChatTool }) {
  const [expanded, setExpanded] = useState(false);
  return (
    <WorkRow
      row={{ key: tool.instanceId, content: { case: 'tool', value: tool } }}
      control={{ expanded, toggle: () => setExpanded(!expanded) }}
    />
  );
}

function WorkGroupView(props: { session: typeof session; group: ChatWorkGroup; revertClock: bigint; active: boolean }) {
  const rows = savedRows([
    create(ChatItemSchema, {
      pos: props.group.first,
      content: { case: 'work', value: props.group },
    }),
  ]);
  const { display, disclosure } = useWorkRows(rows, {
    ...props,
    onWorkConflict: () => {},
  });
  return display.map((row) => (
    <WorkRow
      key={row.key}
      row={row}
      control={
        row.content.case === 'tool' || row.content.case === 'reasoningText'
          ? disclosure(row.previewKey ?? row.key)
          : row.disclosure
      }
    />
  ));
}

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

function mountGroup(group: ChatWorkGroup) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <WorkGroupView session={session} group={group} revertClock={3n} active />
    </QueryClientProvider>,
  );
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
  let currentFirst = pos(0);
  const { rerender } = render(view(last));
  fireEvent.click(screen.getByRole('button', { name: /Tools and progress/ }));
  return (...args: Parameters<typeof view>) => {
    const nextFirst = args[2] ?? pos(0);
    rerender(view(...args));
    if (nextFirst.commitIndex !== currentFirst.commitIndex || nextFirst.partIndex !== currentFirst.partIndex) {
      currentFirst = nextFirst;
      fireEvent.click(screen.getByRole('button', { name: /Tools and progress/, expanded: false }));
    }
  };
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

it('loads the summarized interval only on note expansion and mounts details only on tool expansion', async () => {
  const schema = AgentChatService.method.getChatWork.output;
  const read = mockWork()
    .mockResolvedValueOnce(
      create(schema, {
        segmented: true,
        items: [
          {
            pos: pos(40),
            content: { case: 'progress', value: 'Inspected the files' },
            progressWork: { first: pos(0), last: pos(39), toolCount: 40n },
          },
          { pos: pos(41), content: { case: 'progress', value: 'Nothing else to do' } },
          { pos: pos(42), content: { case: 'reasoningText', value: 'Visible summary' } },
        ],
      }),
    )
    .mockResolvedValueOnce(
      create(schema, {
        items: [
          {
            pos: pos(0),
            content: {
              case: 'tool',
              value: {
                instanceId: 'first',
                name: 'await_event',
                argumentsJson: '{"message":"inspect","note":"keep-hidden"}',
                resultJson: '"result"',
              },
            },
          },
        ],
        nextFirst: pos(32),
      }),
    )
    .mockResolvedValueOnce(
      create(schema, {
        items: [
          {
            pos: pos(39),
            content: {
              case: 'tool',
              value: {
                instanceId: 'last',
                name: 'await_event',
                argumentsJson: '{"message":"last-action"}',
              },
            },
          },
        ],
      }),
    );
  mountGroup(
    create(ChatWorkGroupSchema, {
      first: pos(0),
      last: pos(42),
      progressCount: 2n,
      toolCount: 40n,
      reasoningCount: 1n,
    }),
  );
  expect(read).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: /Tools and progress/ }));
  const note = await screen.findByRole('button', { name: /Inspected the files/ });
  expect(read).toHaveBeenCalledTimes(1);
  expect(read.mock.calls[0][0]).toMatchObject({ segmented: true, expectedRevertClock: 3n });
  expect(screen.queryByRole('button', { name: /Nothing else/ })).toBeNull();
  const reasoningButton = screen.getByRole('button', { name: /^Reasoning/ });
  expect(reasoningButton.getAttribute('aria-expanded')).toBe('false');
  fireEvent.click(reasoningButton);
  expect(reasoningButton.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText('Visible summary')).toBeTruthy();
  fireEvent.click(note);
  const tool = await screen.findByRole('button', { name: /inspect/ });
  expect(read.mock.calls[1][0]).toMatchObject({ first: pos(0), last: pos(39), segmented: false });
  expect(screen.queryByText(/keep-hidden/)).toBeNull();
  fireEvent.click(tool);
  expect(screen.getByText(/keep-hidden/)).toBeTruthy();
  expect(read).toHaveBeenCalledTimes(2);
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await screen.findByText('last-action');
  expect(read.mock.calls[2][0]).toMatchObject({ first: pos(32), last: pos(39) });
  fireEvent.click(note);
  expect(screen.queryByText(/keep-hidden/)).toBeNull();
});

it.each([true, false])('keeps a group independent of its first reasoning item (open page: %s)', async (open) => {
  const page = create(AgentChatService.method.getChatWork.output, {
    segmented: true,
    items: [{ pos: pos(1), content: { case: 'reasoningText', value: 'First thought' } }],
  });
  const read = mockWork().mockResolvedValue(page);
  mountGroup(
    create(ChatWorkGroupSchema, {
      first: pos(1),
      last: pos(1),
      reasoningCount: 1n,
      openPage: open ? page : undefined,
    }),
  );
  const group = screen.getByRole('button', { name: /Tools and progress/ });
  if (!open) fireEvent.click(group);
  const item = await screen.findByRole('button', { name: /^Reasoning/ });
  expect(item.getAttribute('aria-expanded')).toBe('false');
  fireEvent.click(item);
  expect(item.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText('First thought')).toBeTruthy();
  fireEvent.click(item);
  expect(group.getAttribute('aria-expanded')).toBe('true');
  expect(item.getAttribute('aria-expanded')).toBe('false');
  expect(read).toHaveBeenCalledTimes(open ? 0 : 1);
});

it('seeds an open reasoning-only group without fetching and reads older segments backwards', async () => {
  const read = mockWork().mockResolvedValueOnce(
    create(AgentChatService.method.getChatWork.output, {
      segmented: true,
      items: [{ pos: pos(0), content: { case: 'reasoningText', value: 'Earlier' } }],
    }),
  );
  mountGroup(
    create(ChatWorkGroupSchema, {
      first: pos(0),
      last: pos(999),
      reasoningCount: 1000n,
      openPage: {
        segmented: true,
        nextBefore: pos(968),
        items: [{ pos: pos(999), content: { case: 'reasoningText', value: 'Recent' } }],
      },
    }),
  );
  expect(read).not.toHaveBeenCalled();
  const recentButton = screen.getByRole('button', { name: /^Reasoning/ });
  fireEvent.click(recentButton);
  expect(recentButton.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText('Recent')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await waitFor(() => expect(screen.getAllByRole('button', { name: /^Reasoning/ })).toHaveLength(2));
  expect(read.mock.calls[0][0]).toMatchObject({ segmented: true, first: pos(0), last: pos(999), before: pos(968) });
  expect(screen.getByText('Recent')).toBeTruthy();
  expect(screen.getAllByRole('button', { name: /^Reasoning/ })[0].getAttribute('aria-expanded')).toBe('false');
});

const executionId = 'exec_01h455vb4pex5vsknk084sn02q';

it.each([
  ['registered', 'Registered'],
  ['start_unconfirmed', 'Start unconfirmed'],
  ['running', 'Start confirmed, no result yet'],
  ['outcome_unknown', 'Result unknown'],
  ['lost', 'Result unknown'],
])('shows %s with public label collapsed and reveals script/output only when expanded', (phase, expected) => {
  const tool = create(ChatToolSchema, {
    name: 'spawn_script',
    argumentsJson: JSON.stringify({ script: 'echo secret-body', name: 'Build project' }),
    resultJson: JSON.stringify({
      execution_id: executionId,
      phase,
      exit_code: 0,
      signal: 'SIGTERM',
      stdout: 'captured stdout',
      next_offset: 15,
    }),
    isError: phase === 'outcome_unknown',
  });
  const { container } = render(<ToolRow tool={tool} />);
  const heading = screen.getByRole('button', { name: /Build project/ });
  expect(heading.getAttribute('aria-expanded')).toBe('false');
  expect(screen.getByText(executionId)).toBeTruthy();
  expect(screen.getByText(expected)).toBeTruthy();
  expect(container.innerHTML).not.toMatch(/secret-body|captured stdout|SIGTERM|exited|success|finished/i);
  fireEvent.click(heading);
  expect(heading.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText('echo secret-body')).toBeTruthy();
  expect(screen.getByText('captured stdout')).toBeTruthy();
  expect(container.innerHTML).not.toMatch(/SIGTERM|exit_code/);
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
    name: 'spawn_script',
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

it('keeps an older segment and its expanded item when a new open page overlaps', async () => {
  const schema = AgentChatService.method.getChatWork.output;
  const item = (i: number) => ({ pos: pos(i), content: { case: 'reasoningText' as const, value: `note-${i}` } });
  const read = mockWork().mockResolvedValueOnce(create(schema, { segmented: true, items: [item(0)] }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  function view(end: number, sealed = false) {
    const group = create(ChatWorkGroupSchema, {
      first: pos(0),
      last: pos(end),
      reasoningCount: BigInt(end + 1),
      openPage: sealed ? undefined : { segmented: true, nextBefore: pos(end - 1), items: [item(end - 1), item(end)] },
    });
    return (
      <QueryClientProvider client={client}>
        <WorkGroupView session={session} group={group} revertClock={1n} active />
      </QueryClientProvider>
    );
  }
  const { rerender } = render(view(2));
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await waitFor(() => expect(screen.getAllByRole('button', { name: /^Reasoning/ })).toHaveLength(3));
  fireEvent.click(screen.getAllByRole('button', { name: /^Reasoning/ })[0]);
  rerender(view(3));
  expect(screen.getAllByRole('button', { name: /^Reasoning/ })[0].getAttribute('aria-expanded')).toBe('true');
  expect(screen.getAllByRole('button', { name: /^Reasoning/ })).toHaveLength(4);
  expect(read).toHaveBeenCalledTimes(1);
  const final = deferredPage();
  read.mockReturnValueOnce(final.pending);
  rerender(view(4, true));
  expect(screen.getAllByRole('button', { name: /^Reasoning/ })[0].getAttribute('aria-expanded')).toBe('true');
  await act(async () =>
    final.finish(
      create(schema, {
        segmented: true,
        nextBefore: pos(3),
        items: [item(3), item(4)],
      }),
    ),
  );
  await waitFor(() => expect(screen.getAllByRole('button', { name: /^Reasoning/ })).toHaveLength(5));
  expect(screen.getAllByRole('button', { name: /^Reasoning/ })[0].getAttribute('aria-expanded')).toBe('true');
  expect(read).toHaveBeenCalledTimes(2);
});

it('skips absorbed pages and preserves a paged branch when it seals', async () => {
  const schema = AgentChatService.method.getChatWork.output;
  const note = (index: number) => ({
    pos: pos(index),
    content: { case: 'progress' as const, value: `progress-${index}` },
  });
  const item = (index: number) => ({
    pos: pos(index),
    content: { case: 'reasoningText' as const, value: `work-${index}` },
  });
  const read = mockWork()
    .mockResolvedValueOnce(create(schema, { segmented: true, nextBefore: pos(40), items: [item(40), item(41)] }))
    .mockResolvedValueOnce(create(schema, { segmented: true, items: [note(0)] }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  function view(last: number, openPage?: GetChatWorkResponse) {
    const group = create(ChatWorkGroupSchema, {
      first: pos(0),
      last: pos(last),
      reasoningCount: 100n,
      progressCount: 32n,
      openPage,
    });
    return (
      <QueryClientProvider client={client}>
        <WorkGroupView session={session} group={group} revertClock={1n} active />
      </QueryClientProvider>
    );
  }
  const { rerender } = render(
    view(131, create(schema, { segmented: true, nextBefore: pos(100), items: [item(100), item(131)] })),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await waitFor(() => expect(screen.getAllByRole('button', { name: /^Reasoning/ })).toHaveLength(4));
  rerender(
    view(
      132,
      create(schema, {
        segmented: true,
        nextBefore: pos(1),
        items: [note(1), { ...note(132), progressWork: { first: pos(32), last: pos(131), reasoningCount: 100n } }],
      }),
    ),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Load more steps' }));
  await screen.findByText('progress-0');
  expect(read.mock.calls[1][0]).toMatchObject({ before: pos(1), last: pos(132) });
  rerender(view(132));
  expect(screen.getByText('progress-0')).toBeTruthy();
  expect(read).toHaveBeenCalledTimes(2);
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
  const heading = screen.getByRole('button', { expanded: false });
  expect(heading.textContent).toBe(`${m.chat_turn_wait()}${detail}${m.chat_turn_waiting()}`);
  expect(container.querySelector('time')).toBeNull();
  fireEvent.click(heading);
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
    const heading = screen.getByRole('button', { expanded: false });
    expect(heading.textContent).toBe(`${m.chat_turn_wait()}approval${label}`);
    expect(screen.queryByText(/"timestamp"/)).toBeNull();
    fireEvent.click(heading);
    expect(container.querySelector('time')).toBeNull();
    expect(screen.queryByText(m.chat_turn_waitDeadline())).toBeNull();
    expect(JSON.parse(screen.getByText(/"timestamp"/).textContent ?? '')).toEqual(receipt);
    unmount();
  }
});

it('falls back to command preview when spawn_script omits name/title and expands script, env, stdout/stderr, and metadata', () => {
  const tool = create(ChatToolSchema, {
    name: 'spawn_script',
    argumentsJson: JSON.stringify({
      script: 'pnpm test\necho done',
      env: { CI: '1' },
      workdir: '/repo/app',
      shell: 'zsh',
      tty: false,
      yield_time_ms: 5000,
    }),
    resultJson: JSON.stringify({
      execution_id: executionId,
      phase: 'finished',
      exit_code: 0,
      stdout: 'all tests passed\n',
      stderr: 'warn: cache miss\n',
      next_offset: 34,
      eof: true,
    }),
  });
  render(<ToolRow tool={tool} />);
  const button = screen.getByRole('button', { name: /pnpm test/ });
  expect(button.getAttribute('aria-expanded')).toBe('false');
  expect(screen.queryByText(/echo done/)).toBeNull();
  fireEvent.click(button);
  expect(button.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText(/echo done/)).toBeTruthy();
  expect(screen.getByText(/cwd=\/repo\/app/)).toBeTruthy();
  expect(screen.getByText(/interpreter=zsh/)).toBeTruthy();
  expect(screen.getByText('CI=1')).toBeTruthy();
  expect(screen.getByText(/all tests passed/)).toBeTruthy();
  expect(screen.getByText(/warn: cache miss/)).toBeTruthy();
  expect(screen.getByText(/Offset 0 → 34 · EOF/)).toBeTruthy();
});

it('shows where a continued read starts and why output is missing', () => {
  const read = (report: object) =>
    create(ChatToolSchema, {
      name: 'read_output',
      argumentsJson: JSON.stringify({ execution_id: executionId, offset: 12 }),
      resultJson: JSON.stringify({ execution_id: executionId, phase: 'running', ...report }),
    });
  const { rerender } = render(<ToolRow tool={read({ stdout: 'chunk-2', next_offset: 19, has_more: true })} />);
  fireEvent.click(screen.getByRole('button', { name: /Read output/ }));
  expect(screen.getByText('chunk-2')).toBeTruthy();
  expect(screen.getByText('Offset 12 → 19 · More output available')).toBeTruthy();
  rerender(
    <ToolRow tool={read({ stdout: '/w==', stdout_encoding: 'base64', offset: 40, next_offset: 41, lost: true })} />,
  );
  expect(screen.getByText('Offset 40 → 41 · Output lost · Base64')).toBeTruthy();
  rerender(<ToolRow tool={read({ next_offset: 12, unavailable: true })} />);
  expect(screen.getByText('Offset 12 → 12 · Output unavailable')).toBeTruthy();
});

it('shows a write_stdin call that only ends the input', () => {
  const tool = create(ChatToolSchema, {
    name: 'write_stdin',
    argumentsJson: JSON.stringify({ execution_id: executionId, name: 'Finish input', close_stdin: true }),
    resultJson: JSON.stringify({ execution_id: executionId, outcome: 'ok' }),
  });
  render(<ToolRow tool={tool} />);
  fireEvent.click(screen.getByRole('button', { name: /Finish input/ }));
  expect(screen.getByText(/eof=true/)).toBeTruthy();
});

it('renders apply_patch summary with file name, diff stats, expandable patch lines, and respects streaming HistoryOnlyArguments', () => {
  const streamingPatch = create(ChatToolSchema, {
    name: 'apply_patch',
    argumentsJson: '',
    resultJson: '',
  });
  const { rerender } = render(<ToolRow tool={streamingPatch} />);
  const streamBtn = screen.getByRole('button', { name: /Editing files/ });
  fireEvent.click(streamBtn);
  expect(screen.getByText(/Patch text is hidden during streaming/)).toBeTruthy();

  const patchText = [
    '*** Begin Patch',
    '*** Update File: src/app.ts',
    '@@',
    '-const a = 1;',
    '+const a = 2;',
    '+const b = 3;',
    '*** End Patch',
  ].join('\n');
  const settledPatch = create(ChatToolSchema, {
    name: 'apply_patch',
    argumentsJson: JSON.stringify({ patch: patchText }),
    resultJson: JSON.stringify({
      changes: [{ operation: 'update', status: 'applied', moved: false, added: 2, removed: 1 }],
    }),
  });
  rerender(<ToolRow tool={settledPatch} />);
  expect(screen.getByText('Edit app.ts')).toBeTruthy();
  expect(screen.getAllByText('+2').length).toBeGreaterThan(0);
  expect(screen.getAllByText('-1').length).toBeGreaterThan(0);
  expect(screen.getByText('M src/app.ts')).toBeTruthy();
  expect(screen.getByText('Updated')).toBeTruthy();
  expect(screen.getByText('Applied')).toBeTruthy();
  expect(screen.getByText('+ const a = 2;')).toBeTruthy();
  expect(screen.getByText('- const a = 1;')).toBeTruthy();
});

it('renders read_output, write_stdin, stop_execution, workspace_connect, and fallback tools with expandable details', () => {
  const readTool = create(ChatToolSchema, {
    name: 'read_output',
    argumentsJson: JSON.stringify({ execution_id: executionId, offset: 12 }),
    resultJson: JSON.stringify({
      execution_id: executionId,
      phase: 'running',
      stdout: 'chunk-2',
      next_offset: 19,
      has_more: true,
    }),
  });
  const { unmount } = render(<ToolRow tool={readTool} />);
  fireEvent.click(screen.getByRole('button', { name: /Read output/ }));
  expect(screen.getByText('chunk-2')).toBeTruthy();
  expect(screen.getByText(/Offset 12 → 19 · More output available/)).toBeTruthy();
  unmount();

  const writeTool = create(ChatToolSchema, {
    name: 'write_stdin',
    argumentsJson: JSON.stringify({ execution_id: executionId, data: 'yes\n' }),
    resultJson: JSON.stringify({ execution_id: executionId, outcome: 'ok' }),
  });
  const { unmount: unmountWrite } = render(<ToolRow tool={writeTool} />);
  const writeBtn = screen.getByRole('button', { name: /Send terminal input/ });
  expect(screen.getByText('Sent')).toBeTruthy();
  fireEvent.click(writeBtn);
  expect(screen.getByText('yes')).toBeTruthy();
  unmountWrite();

  const stopTool = create(ChatToolSchema, {
    name: 'stop_execution',
    argumentsJson: JSON.stringify({ execution_id: executionId }),
    resultJson: JSON.stringify({ execution_id: executionId, phase: 'finished', exit_code: 143, signal: 'SIGTERM' }),
  });
  const { unmount: unmountStop } = render(<ToolRow tool={stopTool} />);
  fireEvent.click(screen.getByRole('button', { name: /Stop execution/ }));
  expect(screen.getByText(/stop_execution; execution_id=/)).toBeTruthy();
  unmountStop();

  const connectTool = create(ChatToolSchema, {
    name: 'workspace_connect',
    argumentsJson: '{}',
    resultJson: JSON.stringify({
      tenant_id: 'tnt_abc',
      server_origin: 'https://example.com',
      command:
        "(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.test/cli/install-2.3.4.sh' -o \"$d/install.sh\"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum \"$d/install.sh\" || shasum -a 256 \"$d/install.sh\") | awk '{print $1}' ); [ \"$got\" = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' ] || { echo 'installer verification failed' >&2; exit 1; }; sh \"$d/install.sh\" --server 'https://example.com')",
      next_step:
        'Run the command outside a managed session. Open Settings → Workspaces → Connect workspace to generate a one-time code.',
    }),
  });
  const { unmount: unmountConnect } = render(<ToolRow tool={connectTool} />);
  fireEvent.click(screen.getByRole('button', { name: /Workspace connect instructions/ }));
  expect(screen.getByText(/server_origin=https:\/\/example\.com/)).toBeTruthy();
  expect(screen.getByText(/\/cli\/install-2\.3\.4\.sh.*--server 'https:\/\/example\.com'/)).toBeTruthy();
  expect(screen.getByText(/Open Settings → Workspaces → Connect workspace to generate a one-time code/)).toBeTruthy();
  expect(screen.queryByText(/mc_enr_/)).toBeNull();
  unmountConnect();

  const customTool = create(ChatToolSchema, {
    name: 'custom_lookup',
    argumentsJson: JSON.stringify({ title: 'Lookup docs', query: 'folding' }),
    resultJson: JSON.stringify({ hits: 3 }),
  });
  render(<ToolRow tool={customTool} />);
  fireEvent.click(screen.getByRole('button', { name: /Lookup docs/ }));
  expect(screen.getByText('Tool: custom_lookup')).toBeTruthy();
  expect(screen.getByText(/"hits": 3/)).toBeTruthy();
});

it('renders pure timer await_event, await delivery_failed, and redacts inline data URIs in generic tools', () => {
  const timerWait = create(ChatToolSchema, {
    name: 'await_event',
    argumentsJson: JSON.stringify({ timeout: 45 }),
    resultJson: JSON.stringify({ status: 'delivery_failed', delivery_failed_reason: 'channel closed' }),
  });
  const { unmount: unmountWait } = render(<ToolRow tool={timerWait} />);
  const waitBtn = screen.getByRole('button', { name: /45s/ });
  expect(waitBtn.className).toContain('text-danger');
  fireEvent.click(waitBtn);
  expect(screen.getByText('channel closed')).toBeTruthy();
  unmountWait();

  const secretDataUri = `data:image/png;base64,${'A'.repeat(64)}`;
  const mediaGeneric = create(ChatToolSchema, {
    name: 'inspect_blob',
    argumentsJson: JSON.stringify({ image_url: secretDataUri }),
    resultJson: JSON.stringify({ ok: true }),
  });
  render(<ToolRow tool={mediaGeneric} />);
  fireEvent.click(screen.getByRole('button', { name: /inspect_blob/ }));
  expect(screen.queryByText(/AAAA/)).toBeNull();
  expect(screen.getByText(/\[inline image,/)).toBeTruthy();
});

it('renders reasoning collapsed excerpt with colon, switches to bare label when expanded, and renders markdown', () => {
  const [row] = [
    {
      key: '10:0',
      content: { case: 'reasoningText' as const, value: 'Check **bold** step\nsecond line' },
    },
  ];
  function Harness() {
    const [expanded, setExpanded] = useState(false);
    return <WorkRow row={row} control={{ expanded, toggle: () => setExpanded((v) => !v) }} />;
  }
  const { container } = render(<Harness />);
  const btn = screen.getByRole('button', { name: /^Reasoning: Check \*\*bold\*\* step second line$/ });
  expect(btn.getAttribute('aria-expanded')).toBe('false');
  fireEvent.click(btn);
  expect(screen.getByRole('button', { name: 'Reasoning' }).getAttribute('aria-expanded')).toBe('true');
  expect(container.querySelector('[data-testid="history-reasoning-guide"]')).toBeTruthy();
  expect(container.querySelector('strong')?.textContent).toBe('bold');
});
