import { fromJsonString } from '@bufbuild/protobuf'
import { AgentStreamService } from '@memoh/api-sdk'
import { expect, it } from 'vitest'
import scenario from '../../../../../packages/chat-core/tests/fixtures/watch-turn.json'
import { applyUpdate, preview, subscription } from './chatTurn'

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
