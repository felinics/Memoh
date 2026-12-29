import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { AgentChatService, AgentStreamService, ChatOutcome, ConversationStateSchema } from '@memoh/api-sdk';
import { describe, expect, it } from 'vitest';
import type { ConversationView } from './chatHistory';
import { applyUpdate, preview, savedRows, subscription, transcript } from './chatTurn';

const frame = AgentStreamService.method.watchTurn.output;
const conversation = AgentChatService.method.getConversation.output;
const messageId = 'owner';

function stream(draft?: string) {
  const turn = subscription(messageId, { providerId: 'provider', model: 'model' }, draft);
  return {
    send: (requestIndex: number, update: MessageInitShape<typeof frame>) => {
      applyUpdate(turn, create(frame, { requestIndex, ...update }));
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

describe('chat preview boundaries', () => {
  it('projects disjoint requests independently of later progress', () => {
    const { send, read } = stream();
    const parts = Array.from({ length: 5 }, (_, i) => {
      const part = stream();
      const delta = { requestBaseCommitIndex: BigInt(i * 2), event: { case: 'textDelta', value: 'x' } } as const;
      send(i + 1, delta);
      part.send(i + 1, delta);
      return part;
    });
    for (let head = 0n; head <= BigInt(parts.length * 2); head++) {
      expect(read(head)).toEqual(parts.flatMap((part) => part.read(head)));
    }
  });

  it('removes only recorded echoes when the original input has left the window', () => {
    const { send, read } = stream('same text');
    send(1, { event: { case: 'textDelta', value: 'old preview' } });
    const pending = [
      { messageId: 'recorded', text: 'same text' },
      { messageId: 'queued', text: 'same text' },
    ];
    const rows = read(14n, {
      state: { activeMessageId: 'other', pending },
      recordedMessageIds: [messageId, 'recorded'],
      nextBefore: { commitIndex: 11n },
      items: [{ pos: { commitIndex: 14n }, content: { case: 'finalText', value: 'saved' } }],
    });
    expect(rows.map((row) => row.key)).toEqual(['14:0', 'user:queued']);
  });

  it('keeps queued input and the next generation after an earlier outcome', () => {
    const { send, read } = stream();
    send(1, { event: { case: 'textDelta', value: 'draft' } });
    send(1, { event: { case: 'requestCommitIndex', value: 4n } });
    const history = create(conversation, {
      items: [
        { pos: { commitIndex: 3n }, content: { case: 'user', value: { messageId, text: 'first' } } },
        { pos: { commitIndex: 4n }, content: { case: 'finalText', value: 'saved' } },
        { pos: { commitIndex: 4n, partIndex: 1 }, content: { case: 'outcome', value: ChatOutcome.SUCCESS } },
      ],
    });
    const next = { messageId: 'follow-up', text: 'next' };
    const queued = read(4n, { items: history.items, state: { pending: [next] } });
    expect(queued.map((row) => row.key)).toEqual(['3:0', '4:0', '4:1', 'user:follow-up']);
    send(2, { event: { case: 'textDelta', value: 'answer' } });
    const rows = read(5n, {
      items: [...history.items, { pos: { commitIndex: 5n }, content: { case: 'user', value: next } }],
    });
    expect(rows.map((row) => row.content.case)).toEqual(['user', 'finalText', 'outcome', 'user', 'preview']);
    expect(rows.at(-1)?.content.value).toBe('answer');
  });

  it('uses the fixed head on replay, not the visible count or the input page', () => {
    const { send, read } = stream('first');
    send(1, { event: { case: 'requestCommitIndex', value: 4n } });
    send(2, { event: { case: 'textDelta', value: '  ' } });
    send(2, { event: { case: 'requestCommitIndex', value: 6n } });
    send(3, { event: { case: 'textDelta', value: 'older' } });
    send(3, { event: { case: 'requestCommitIndex', value: 8n } });
    send(4, { offset: '8-1', event: { case: 'textDelta', value: 'current' } });
    send(4, { offset: '8-1', event: { case: 'textDelta', value: 'current' } });
    send(4, { offset: '9-1', event: { case: 'requestCommitIndex', value: 12n } });
    const page = { nextBefore: { commitIndex: 9n } };
    expect(read(11n, page).map((row) => row.content.value)).toEqual(['current']);
    expect(read(12n, page)).toEqual([]);
    const full = read(11n, {
      items: [
        { pos: { commitIndex: 2n }, content: { case: 'user', value: { messageId, text: 'first' } } },
        { pos: { commitIndex: 4n }, content: { case: 'commentary', value: 'final frame only' } },
        { pos: { commitIndex: 8n }, content: { case: 'commentary', value: 'committed' } },
      ],
    });
    expect(full.map((row) => row.key)).toEqual(['2:0', '4:0', '8:0', 'reply:owner:4:0']);
  });

  it('orders native text separately and retires only the settled tool instance at its commit', () => {
    const { send, read } = stream();
    send(1, { outputIndex: 7n, event: { case: 'textDelta', value: 'later' } });
    send(1, { outputIndex: 5n, event: { case: 'textDelta', value: 'earlier' } });
    send(1, { event: { case: 'requestCommitIndex', value: 8n } });
    const call = { instanceId: 'call', name: 'tool' };
    send(1, { event: { case: 'tool', value: call } });
    expect(read(7n).map((row) => row.key)).toEqual(['reply:owner:1:5', 'reply:owner:1:7', 'tool:call']);
    send(1, { toolCommitIndex: 10n, event: { case: 'tool', value: { ...call, resultJson: '{}' } } });
    send(2, { event: { case: 'textDelta', value: 'after tool' } });
    const pending = read(9n, {
      items: [
        { pos: { commitIndex: 6n }, content: { case: 'work', value: { toolCount: 3n } } },
        { content: { case: 'tool', value: call } },
      ],
    });
    expect(pending.map((row) => row.key)).toEqual(['group:6:0', 'tool:call', 'reply:owner:2:0']);
    expect(pending[0].pos).toMatchObject({ commitIndex: 6n, partIndex: 0 });
    expect(pending[1].content.value).toMatchObject({ instanceId: 'call', resultJson: '{}' });
    expect(read(10n).map((row) => row.content.value)).toEqual(['after tool']);
  });
});
