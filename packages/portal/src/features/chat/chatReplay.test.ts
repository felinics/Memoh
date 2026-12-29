import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { AgentChatService, AgentStreamService, ConversationStateSchema } from '@memoh/api-sdk';
import { expect, it } from 'vitest';
import type { ConversationView } from './chatHistory';
import { applyUpdate, preview, savedRows, subscription, transcript } from './chatTurn';

const frame = AgentStreamService.method.watchTurn.output;
const conversation = AgentChatService.method.getConversation.output;
const messageId = 'owner';

function replay({ headCommitIndex, ...page }: MessageInitShape<typeof conversation> & { headCommitIndex: bigint }) {
  const turn = subscription(messageId, { providerId: 'provider', model: 'model' });
  const head: ConversationView = {
    ...create(conversation, page),
    ...create(ConversationStateSchema, { activeMessageId: messageId, turnOpen: true, headCommitIndex }),
    ...turn.target,
  };
  const rows = savedRows(head.items);
  return {
    send: (requestIndex: number, update: MessageInitShape<typeof frame>) => {
      applyUpdate(turn, create(frame, { requestIndex, ...update }));
      return turn.afterOffset;
    },
    read: (phase = 'streaming') => {
      return transcript(rows, head, preview(turn, phase)).map(({ content }) => content.value);
    },
  };
}

it('distinguishes an applied control from a positive turn close and rejects a zero clock', () => {
  const target = { providerId: 'provider', model: 'model' };
  const control = subscription('config', target);
  applyUpdate(control, create(frame, { event: { case: 'controlApplied', value: {} } }));
  expect(control.controlApplied).toBe(true);
  expect(control.completedClock).toBeUndefined();
  expect(control.outputs.size).toBe(0);
  expect(transcript([], null, preview(control, 'streaming'))).toEqual([]);

  const turn = subscription(messageId, target);
  expect(() => applyUpdate(turn, create(frame, { event: { case: 'completedTurnClock', value: 0n } }))).toThrow(
    'Invalid completed turn clock',
  );
  expect(turn.completedClock).toBeUndefined();
  applyUpdate(turn, create(frame, { event: { case: 'completedTurnClock', value: 4n } }));
  expect(turn.completedClock).toBe(4n);
  expect(turn.controlApplied).toBeUndefined();
});

it('keeps a replayed delta off screen across disconnects until the stream catches up to the page', () => {
  const { send, read } = replay({
    headCommitIndex: 7n,
    nextBefore: { commitIndex: 7n },
    items: [{ pos: { commitIndex: 7n }, content: { case: 'commentary', value: 'saved' } }],
  });
  expect(send(1, { offset: '1-0', event: { case: 'textDelta', value: 'older' } })).toBe('1-0');
  expect(read()).toEqual(['saved']);
  expect(read('reconnecting')).toEqual(['saved']);
  send(1, { event: { case: 'requestCommitIndex', value: 6n } });
  send(2, { event: { case: 'textDelta', value: 'sav' } });
  expect(read()).toEqual(['saved']);
  send(2, { event: { case: 'requestCommitIndex', value: 7n } });
  send(3, { event: { case: 'textDelta', value: 'sav' } });
  expect(read()).toEqual(['saved', 'sav']);
});

it('streams immediately when the open input is the only new commit', () => {
  const { send, read } = replay({
    headCommitIndex: 5n,
    items: [
      { pos: { commitIndex: 4n }, content: { case: 'finalText', value: 'prior turn' } },
      { pos: { commitIndex: 5n }, content: { case: 'user', value: { messageId, text: 'question' } } },
    ],
  });
  send(1, { event: { case: 'textDelta', value: 'answer' } });
  expect(read().at(-1)).toBe('answer');
});

it('skips joined inputs but still waits for the preceding reply marker', () => {
  const { send, read } = replay({
    headCommitIndex: 5n,
    items: [
      { pos: { commitIndex: 3n }, content: { case: 'user', value: { messageId, text: 'first' } } },
      { pos: { commitIndex: 4n }, content: { case: 'commentary', value: 'saved' } },
      { pos: { commitIndex: 5n }, content: { case: 'user', value: { messageId: 'joined', text: 'next' } } },
    ],
  });
  send(1, { event: { case: 'textDelta', value: 'saved' } });
  expect(read('reconnecting')).toHaveLength(3);
  send(1, { event: { case: 'requestCommitIndex', value: 4n } });
  send(2, { event: { case: 'textDelta', value: 'answer' } });
  expect(read().at(-1)).toBe('answer');
});

it('buffers an uncertain delta and reveals it when its request commits beyond the loaded head', () => {
  const { send, read } = replay({ headCommitIndex: 8n, nextBefore: { commitIndex: 6n } });
  send(1, { event: { case: 'textDelta', value: 'new' } });
  expect(read()).toEqual([]);
  send(1, { event: { case: 'requestCommitIndex', value: 9n } });
  expect(read()).toEqual(['new']);
});

it('streams immediately after a non-displayable resume, compaction or settings commit', () => {
  const { send, read } = replay({
    headCommitIndex: 3n,
    items: [{ pos: { commitIndex: 2n }, content: { case: 'finalText', value: 'prior' } }],
  });
  send(1, { requestBaseCommitIndex: 3n, event: { case: 'textDelta', value: 'new' } });
  expect(read()).toEqual(['prior', 'new']);
});

it('hides a replayed fragment but shows the next live request after a progress group', () => {
  const { send, read } = replay({
    headCommitIndex: 5n,
    items: [
      { pos: { commitIndex: 4n }, content: { case: 'commentary', value: 'saved' } },
      { pos: { commitIndex: 5n }, content: { case: 'work', value: { progressCount: 1n } } },
    ],
  });
  send(1, { offset: '1-0', requestBaseCommitIndex: 3n, event: { case: 'textDelta', value: 'sav' } });
  expect(read('reconnecting')).toHaveLength(2);
  send(1, { event: { case: 'requestCommitIndex', value: 4n } });
  send(2, { offset: '2-0', requestBaseCommitIndex: 5n, event: { case: 'textDelta', value: 'live' } });
  expect(read()).toEqual(['saved', expect.objectContaining({ progressCount: 1n }), 'live']);
});
