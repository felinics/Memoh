import { fromJsonString } from '@bufbuild/protobuf'
import { AgentStreamService, MemohApiError } from '@memoh/api-sdk'
import { expect, it } from 'vitest'
import submission from '../../../../../packages/chat-core/tests/fixtures/submission.json'
import scenario from '../../../../../packages/chat-core/tests/fixtures/watch-turn.json'
import { applyUpdate, preview, submissionFailure, subscription } from './chatTurn'

it('distinguishes an explicit receipt from a rejected write under rate limiting', () => {
  const { conversationId, messageId, cases } = submission
  for (const { status, code, receipt, expected } of cases) {
    const error = new MemohApiError({
      kind: 'resource_exhausted',
      status,
      code,
      metadata: receipt ? { admitted_conversation_id: conversationId, admitted_message_id: receipt } : {},
      message: '',
      retryable: true,
      retryAfterMs: 5200,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      cause: undefined,
    })
    if (expected === 'rejected') {
      expect(() => submissionFailure(error, conversationId, messageId)).toThrow(error)
    } else {
      expect(expected).toBe('admitted')
      expect(submissionFailure(error, conversationId, messageId)).toEqual({ admitted: true, dispatchId: messageId })
    }
  }
})

it('treats cursors outside the unsigned decimal wire format as opaque', () => {
  for (const offset of scenario.opaqueOffsets) {
    const turn = subscription(scenario.messageId, { providerId: 'provider', model: 'model' })
    for (const cursor of ['2-1', '2-0', offset, offset]) {
      const event = { offset: cursor, requestIndex: 1, textDelta: 'x' }
      applyUpdate(turn, fromJsonString(AgentStreamService.method.watchTurn.output, JSON.stringify(event)))
    }
    expect(turn.afterOffset).toBe(offset)
    expect(preview(turn, 'streaming').items[0]?.content.value).toBe('xx')
  }
})

it('keeps the shared turn preview and resume cursor across deliveries', () => {
  const turn = subscription(scenario.messageId, { providerId: 'provider', model: 'model' })
  expect(scenario.batches.length).toBeGreaterThan(0)
  for (const { events, expected } of scenario.batches) {
    for (const event of events) {
      applyUpdate(turn, fromJsonString(AgentStreamService.method.watchTurn.output, JSON.stringify(event)))
    }
    const live = preview(turn, 'streaming')
    expect({
      afterOffset: turn.afterOffset,
      committedThrough: live.committedThrough.toString(),
      completedClock: turn.completedClock?.toString() ?? null,
      commits: live.items.map(({ commitIndex }) => commitIndex?.toString() ?? null),
      rows: live.items.map(({ key, content }) => [key, content.case === 'tool' ? content.value.resultJson : content.value]),
    }).toEqual(expected)
  }
})
