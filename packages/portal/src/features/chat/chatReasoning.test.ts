// @vitest-environment happy-dom
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentStreamService,
  ChatOutcome,
  ConversationStateSchema,
  ObservedSettingsSchema,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { createElement, type ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { chatClient, chatStreamClient, type ConversationView } from './chatHistory';
import { applyUpdate, preview, savedRows, subscription, transcript, useChatTurn, type ChatDraft } from './chatTurn';

vi.mock('#shared/api/transport', () => ({
  TENANT_ID_HEADER: 'X-Tenant-Id',
  portalTransport: {
    stream: (_method: unknown, signal: AbortSignal) =>
      new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })),
  },
}));

const frame = AgentStreamService.method.watchTurn.output;
const conversation = AgentChatService.method.getConversation.output;
const messageId = 'owner';
const target = { providerId: 'provider', model: 'model' };
const session = { userId: 'user', tenantId: 'team', conversationId: 'conv-reasoning', resume: true };

function stream(draft?: string) {
  const turn = subscription(messageId, target, draft);
  return {
    turn,
    send: (requestIndex: number, update: MessageInitShape<typeof frame>) => {
      const phase = applyUpdate(turn, create(frame, { requestIndex, ...update }));
      return phase;
    },
    read: (headCommitIndex: bigint, data: MessageInitShape<typeof conversation> = {}) => {
      const head: ConversationView = {
        ...create(conversation, data),
        ...create(ConversationStateSchema, {
          activeMessageId: messageId,
          turnOpen: true,
          headCommitIndex,
          ...data.state,
        }),
        ...turn.target,
      };
      return transcript(savedRows(head.items), head, preview(turn, 'streaming'));
    },
  };
}

function page(data: MessageInitShape<typeof conversation> = {}) {
  const result = create(conversation, data);
  const state = (result.state ??= create(ConversationStateSchema));
  state.conversationId = data.state?.conversationId ?? session.conversationId;
  state.initialized = data.state?.initialized ?? true;
  state.settings ??= create(ObservedSettingsSchema, target);
  state.turnClock = data.state?.turnClock ?? 4n;
  return result;
}

function gate() {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { pending, open: release };
}

function wrapper(client: QueryClient) {
  return ({ children }: { children: ReactNode }) => createElement(QueryClientProvider, { client }, children);
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  setActiveTenantId(null);
});

describe('reasoning preview accumulation and ordering', () => {
  it('accumulates reasoning and text independently per request, output index, and kind', () => {
    const { send, read } = stream();
    send(1, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'think ' } });
    send(1, { outputIndex: 0n, event: { case: 'textDelta', value: 'reply ' } });
    send(1, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'more' } });
    send(1, { outputIndex: 0n, event: { case: 'textDelta', value: 'here' } });
    send(2, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'next' } });
    const rows = read(0n);
    expect(rows.map((row) => ({ key: row.key, content: row.content }))).toEqual([
      { key: 'reasoning:owner:1:0', content: { case: 'reasoningText', value: 'think more' } },
      { key: 'reply:owner:1:0', content: { case: 'preview', value: 'reply here' } },
      { key: 'reasoning:owner:2:0', content: { case: 'reasoningText', value: 'next' } },
    ]);
    // Preview rows carry only public fields and never attach private reasoning state.
    for (const row of rows) {
      expect(Object.keys(row).toSorted()).toEqual(['commitIndex', 'content', 'key', 'through']);
    }
  });

  it('sorts reasoning and text by native bigint output index with reasoning before text on ties', () => {
    const { send, read } = stream();
    send(1, { outputIndex: 7n, event: { case: 'textDelta', value: 'final' } });
    send(1, { outputIndex: 3n, event: { case: 'reasoningDelta', value: 'second' } });
    send(1, { outputIndex: 2n, event: { case: 'textDelta', value: 'commentary' } });
    send(1, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'first' } });
    send(1, { outputIndex: 3n, event: { case: 'textDelta', value: 'tied' } });
    send(1, { outputIndex: 10n, event: { case: 'reasoningDelta', value: 'late' } });
    send(1, { event: { case: 'tool', value: { instanceId: 'call-1', name: 'lookup' } } });
    expect(read(0n).map((row) => row.key)).toEqual([
      'reasoning:owner:1:0',
      'reply:owner:1:2',
      'reasoning:owner:1:3',
      'reply:owner:1:3',
      'reply:owner:1:7',
      'reasoning:owner:1:10',
      'tool:call-1',
    ]);
  });

  it('skips empty and whitespace-only reasoning until visible text arrives and deduplicates offsets', () => {
    const { turn, send, read } = stream();
    expect(send(1, { offset: '1-0', requestBaseCommitIndex: 5n, event: { case: 'reasoningDelta', value: '' } })).toBe(
      undefined,
    );
    expect(turn.afterOffset).toBe('1-0');
    expect(turn.outputs.get(1)?.base).toBe(0n);

    expect(
      send(1, { offset: '1-1', requestBaseCommitIndex: 3n, event: { case: 'reasoningDelta', value: '  \n' } }),
    ).toBe('streaming');
    expect(read(3n)).toEqual([]);
    expect(turn.afterOffset).toBe('1-1');

    // Duplicate offset is ignored.
    expect(send(1, { offset: '1-1', event: { case: 'reasoningDelta', value: 'ignored' } })).toBeUndefined();
    expect(read(3n)).toEqual([]);

    expect(send(1, { offset: '1-2', event: { case: 'reasoningDelta', value: 'plan' } })).toBe('streaming');
    expect(read(3n).map((row) => ({ key: row.key, content: row.content }))).toEqual([
      { key: 'reasoning:owner:1:0', content: { case: 'reasoningText', value: '  \nplan' } },
    ]);
  });

  it('retires reasoning and text together on requestCommitIndex and advances later requests', () => {
    const { send, read } = stream();
    send(1, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'thought 1' } });
    send(1, { outputIndex: 1n, event: { case: 'textDelta', value: 'answer 1' } });
    send(1, { event: { case: 'requestCommitIndex', value: 4n } });
    send(2, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'thought 2' } });
    expect(read(3n).map((row) => row.key)).toEqual(['reasoning:owner:1:0', 'reply:owner:1:1', 'reasoning:owner:2:0']);
    expect(read(4n).map((row) => row.key)).toEqual(['reasoning:owner:2:0']);

    send(2, { event: { case: 'requestCommitIndex', value: 6n } });
    send(3, { outputIndex: 0n, event: { case: 'textDelta', value: 'after reasoning-only' } });
    expect(read(5n).map((row) => row.key)).toEqual(['reasoning:owner:2:0', 'reply:owner:3:0']);
    expect(read(6n).map((row) => row.key)).toEqual(['reply:owner:3:0']);
  });

  it('applies no-marker replayHead and failureNotice rules to reasoning previews', () => {
    const { send, read } = stream('question');
    send(1, { requestBaseCommitIndex: 3n, event: { case: 'reasoningDelta', value: 'buffered' } });
    const paged = { nextBefore: { commitIndex: 4n } };
    expect(read(4n, paged)).toEqual([]);
    expect(read(3n, paged).map((row) => row.key)).toEqual(['reasoning:owner:1:0']);

    const openInput: MessageInitShape<typeof conversation> = {
      items: [
        { pos: { commitIndex: 2n }, content: { case: 'finalText', value: 'prior' } },
        { pos: { commitIndex: 3n }, content: { case: 'user', value: { messageId, text: 'question' } } },
      ],
    };
    expect(read(3n, openInput).map((row) => row.key)).toEqual(['2:0', '3:0', 'reasoning:owner:1:0']);

    send(1, { event: { case: 'failureNotice', value: 'Generation failed' } });
    send(2, { outputIndex: 0n, event: { case: 'reasoningDelta', value: 'committed reasoning' } });
    send(2, { event: { case: 'requestCommitIndex', value: 6n } });
    const failed = read(3n, openInput);
    expect(failed.map((row) => row.key)).toEqual(['2:0', '3:0', 'reasoning:owner:2:0', 'notice:owner']);
  });

  it('keeps committed reasoningText rows without previewKey and preserves raw text', () => {
    const items = create(conversation, {
      items: [
        { pos: { commitIndex: 7n, partIndex: 1 }, content: { case: 'work', value: { toolCount: 2n } } },
        { pos: { commitIndex: 8n, partIndex: 2 }, content: { case: 'reasoningText', value: '  raw note  ' } },
      ],
    }).items;
    const rows = savedRows(items);
    expect(rows).toEqual([
      {
        key: 'group:7:1',
        pos: items[0].pos,
        previewKey: undefined,
        hasNotice: false,
        content: items[0].content,
      },
      {
        key: '8:2',
        pos: items[1].pos,
        previewKey: undefined,
        hasNotice: false,
        content: { case: 'reasoningText', value: '  raw note  ' },
      },
    ]);
    expect(rows[0].pos).toBe(items[0].pos);
    expect(rows[1].pos).toBe(items[1].pos);
    expect(() =>
      savedRows([
        create(conversation, {
          items: [{ content: { case: 'reasoningText', value: 'missing pos' } }],
        }).items[0],
      ]),
    ).toThrow('Missing conversation position');
  });

  it('keeps live user and tools references stable across token deltas', () => {
    const { turn, send } = stream('question');
    send(1, { outputIndex: 0n, event: { case: 'textDelta', value: 'hello ' } });
    send(1, { event: { case: 'tool', value: { instanceId: 't1', name: 'read' } } });
    const first = preview(turn, 'executing');
    send(1, { outputIndex: 0n, event: { case: 'textDelta', value: 'world' } });
    send(2, { outputIndex: 0n, requestBaseCommitIndex: 4n, event: { case: 'reasoningDelta', value: 'next' } });
    const second = preview(turn, 'streaming');
    expect(second.user).toBe(first.user);
    expect(second.tools).toBe(first.tools);
  });

  it('deduplicates failureNotice against saved rows anchored at the last live user message', () => {
    const { send, read } = stream();
    send(1, { event: { case: 'failureNotice', value: 'Upstream error' } });
    const beforeUser = read(5n, {
      items: [
        { pos: { commitIndex: 1n }, content: { case: 'failureNotice', value: 'Upstream error' } },
        { pos: { commitIndex: 2n }, content: { case: 'user', value: { messageId, text: 'retry' } } },
      ],
    });
    expect(beforeUser.map((row) => row.key)).toEqual(['1:0', '2:0', 'notice:owner']);

    const afterUser = read(5n, {
      items: [
        { pos: { commitIndex: 2n }, content: { case: 'user', value: { messageId, text: 'retry' } } },
        { pos: { commitIndex: 3n }, content: { case: 'failureNotice', value: 'Upstream error' } },
      ],
    });
    expect(afterUser.map((row) => row.key)).toEqual(['2:0', '3:0']);
  });

  it('preserves detailed upstream failureNotice alongside UPSTREAM_FAILED outcome while suppressing legacy generic notice', () => {
    const detailed = savedRows(
      create(conversation, {
        items: [
          {
            pos: { commitIndex: 4n, partIndex: 0 },
            content: { case: 'failureNotice', value: 'Model not found (HTTP 404): code=model_not_found' },
          },
          { pos: { commitIndex: 4n, partIndex: 1 }, content: { case: 'outcome', value: ChatOutcome.UPSTREAM_FAILED } },
        ],
      }).items,
    );
    expect(detailed.map((row) => row.content.case)).toEqual(['failureNotice', 'outcome']);
    expect(detailed[1]?.hasNotice).toBe(true);
  });
});

describe('useChatTurn stableItems and tailItems', () => {
  it('returns explicit empty arrays when no conversation or live data is loaded', () => {
    setActiveTenantId(session.tenantId, { userId: session.userId });
    vi.spyOn(chatClient, 'getConversation').mockReturnValue(new Promise(() => {}));
    const drafts = new Map<string, ChatDraft>();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = renderHook(() => useChatTurn(session, drafts, vi.fn<(text: string) => () => boolean>()), {
      wrapper: wrapper(client),
    });
    expect(result.current.stableItems).toEqual([]);
    expect(result.current.tailItems).toEqual([]);
    expect(result.current.items).toEqual([]);
  });

  it('keeps stableItems reference intact across reasoning/text deltas and tool overrides', async () => {
    setActiveTenantId(session.tenantId, { userId: session.userId });
    const stepTool = gate();
    const stepDelta1 = gate();
    const stepDelta2 = gate();
    const stepClose = gate();
    const historyRead = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(
      page({
        state: { turnClock: 5n, headCommitIndex: 9n, turnOpen: true, activeMessageId: messageId },
        items: [
          { pos: { commitIndex: 1n }, content: { case: 'user', value: { messageId, text: 'run' } } },
          { pos: { commitIndex: 2n }, content: { case: 'commentary', value: 'checking' } },
          { content: { case: 'tool', value: { instanceId: 'c1', name: 'search' } } },
        ],
      }),
    );
    vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      yield create(frame, {
        requestIndex: 1,
        offset: '10-0',
        requestBaseCommitIndex: 9n,
        event: { case: 'reasoningDelta', value: 'first thought' },
      });
      await stepTool.pending;
      yield create(frame, {
        requestIndex: 1,
        offset: '10-1',
        toolCommitIndex: 10n,
        event: { case: 'tool', value: { instanceId: 'c1', name: 'search', resultJson: '{"ok":true}' } },
      });
      await stepDelta1.pending;
      yield create(frame, {
        requestIndex: 2,
        outputIndex: 0n,
        offset: '10-2',
        requestBaseCommitIndex: 9n,
        event: { case: 'reasoningDelta', value: 'second thought' },
      });
      await stepDelta2.pending;
      yield create(frame, {
        requestIndex: 2,
        outputIndex: 1n,
        offset: '10-3',
        requestBaseCommitIndex: 9n,
        event: { case: 'textDelta', value: 'answer' },
      });
      await stepClose.pending;
      yield create(frame, { offset: '10-4', event: { case: 'completedTurnClock', value: 5n } });
    });
    const drafts = new Map<string, ChatDraft>();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { result } = renderHook(() => useChatTurn(session, drafts, vi.fn<(text: string) => () => boolean>()), {
      wrapper: wrapper(client),
    });

    await waitFor(() => expect(result.current.tailItems.map((row) => row.key)).toEqual(['reasoning:owner:1:0']));
    const initialStable = result.current.stableItems;
    expect(initialStable.map((row) => row.key)).toEqual(['1:0', '2:0', 'tool:c1']);
    expect(result.current.items).toEqual([...initialStable, ...result.current.tailItems]);

    // Typing a draft does not alter the lazy merged items reference.
    const mergedBeforeDraft = result.current.items;
    act(() => result.current.setDraft('notes'));
    expect(result.current.stableItems).toBe(initialStable);
    expect(result.current.items).toBe(mergedBeforeDraft);

    // Live tool result overrides the pending tool row once in stableItems without duplicating in tailItems.
    stepTool.open();
    await waitFor(() =>
      expect(result.current.stableItems[2]?.content.value).toMatchObject({
        instanceId: 'c1',
        resultJson: '{"ok":true}',
      }),
    );
    const stableWithTool = result.current.stableItems;
    expect(stableWithTool).not.toBe(initialStable);
    expect(result.current.tailItems.map((row) => row.key)).toEqual(['reasoning:owner:1:0']);

    // Subsequent reasoning and text deltas keep stableItems reference-identical.
    stepDelta1.open();
    await waitFor(() =>
      expect(result.current.tailItems.map((row) => row.key)).toEqual(['reasoning:owner:1:0', 'reasoning:owner:2:0']),
    );
    expect(result.current.stableItems).toBe(stableWithTool);

    stepDelta2.open();
    await waitFor(() =>
      expect(result.current.tailItems.map((row) => row.key)).toEqual([
        'reasoning:owner:1:0',
        'reasoning:owner:2:0',
        'reply:owner:2:1',
      ]),
    );
    expect(result.current.stableItems).toBe(stableWithTool);
    expect(result.current.items).toEqual([...stableWithTool, ...result.current.tailItems]);

    // Catching up history settles the live tail cleanly.
    historyRead.mockResolvedValue(
      page({
        state: { turnClock: 5n, headCommitIndex: 11n, turnOpen: false },
        items: [
          { pos: { commitIndex: 1n }, content: { case: 'user', value: { messageId, text: 'run' } } },
          { pos: { commitIndex: 2n }, content: { case: 'commentary', value: 'checking' } },
          {
            pos: { commitIndex: 10n },
            content: { case: 'tool', value: { instanceId: 'c1', name: 'search', resultJson: '{"ok":true}' } },
          },
          { pos: { commitIndex: 11n }, content: { case: 'finalText', value: 'answer' } },
        ],
      }),
    );
    stepClose.open();
    await waitFor(() => expect(result.current.live).toBeNull());
    expect(result.current.tailItems).toEqual([]);
    expect(result.current.stableItems.map((row) => row.key)).toEqual(['1:0', '2:0', '10:0', '11:0']);
    expect(result.current.items).toBe(result.current.stableItems);
  });
});
