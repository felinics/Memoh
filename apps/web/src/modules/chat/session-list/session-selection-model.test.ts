import { describe, expect, it, vi } from 'vitest'
import {
  orderSessionsForBatchDelete,
  runBatchSessionDelete,
  toggleSessionSelectionKey,
} from './session-selection-model'

function item(id: string, botId = 'bot-a') {
  return { id, botId }
}

function deferred() {
  let resolve!: () => void
  const promise = new Promise<void>((done) => {
    resolve = done
  })
  return { promise, resolve }
}

describe('toggleSessionSelectionKey', () => {
  it('adds and removes keys without mutating the previous set', () => {
    const initial = new Set(['bot-a:1'])
    const added = toggleSessionSelectionKey(initial, 'bot-a:2')
    expect([...initial]).toEqual(['bot-a:1'])
    expect([...added].sort()).toEqual(['bot-a:1', 'bot-a:2'])

    const removed = toggleSessionSelectionKey(added, 'bot-a:1')
    expect([...removed]).toEqual(['bot-a:2'])
  })

  it('keeps keys from different bots distinct', () => {
    const next = toggleSessionSelectionKey(new Set(['bot-a:shared']), 'bot-b:shared')
    expect(next.size).toBe(2)
  })
})

describe('orderSessionsForBatchDelete', () => {
  it('places the active session last while preserving the rest order', () => {
    const input = [item('1'), item('2'), item('3'), item('4')]
    const ordered = orderSessionsForBatchDelete(input, 'bot-a', '2')
    expect(ordered.map(entry => entry.id)).toEqual(['1', '3', '4', '2'])
    expect(input.map(entry => entry.id)).toEqual(['1', '2', '3', '4'])
  })

  it('only matches the active session within its bot scope', () => {
    const input = [item('1', 'bot-a'), item('2', 'bot-a'), item('1', 'bot-b')]
    expect(orderSessionsForBatchDelete(input, 'bot-b', '1').map(entry => entry.botId))
      .toEqual(['bot-a', 'bot-a', 'bot-b'])
    expect(orderSessionsForBatchDelete(input, null, '1').map(entry => entry.id))
      .toEqual(['2', '1', '1'])
  })

  it('leaves order unchanged when active session is not in selection', () => {
    const input = [item('1'), item('2')]
    expect(orderSessionsForBatchDelete(input, 'bot-a', 'missing').map(entry => entry.id))
      .toEqual(['1', '2'])
  })
})

describe('runBatchSessionDelete', () => {
  it('limits concurrency and starts the active session only after non-active deletions settle', async () => {
    const input = [item('active'), item('1'), item('2'), item('3'), item('4')]
    const gates = new Map(['1', '2', '3', '4'].map(id => [id, deferred()]))
    const started: string[] = []
    let activeNonActive = 0
    let maxInFlight = 0

    const pending = runBatchSessionDelete({
      items: input,
      activeBotId: 'bot-a',
      activeSessionId: 'active',
      concurrency: 3,
      deleteOne: async (entry) => {
        started.push(entry.id)
        if (entry.id !== 'active') {
          activeNonActive += 1
          maxInFlight = Math.max(maxInFlight, activeNonActive)
          await gates.get(entry.id)!.promise
          activeNonActive -= 1
        }
      },
    })

    await vi.waitFor(() => expect(started).toEqual(['1', '2', '3']))
    for (const gate of gates.values()) gate.resolve()
    const result = await pending

    expect(maxInFlight).toBe(3)
    expect(started).toEqual(['1', '2', '3', '4', 'active'])
    expect(result.deleted.map(entry => entry.id)).toEqual(['1', '2', '3', '4', 'active'])
    expect(result.failed).toEqual([])
    expect(result.aborted).toBe(false)
  })

  it('continues after partial failures and reports failed items in order with the first error', async () => {
    const input = [item('active'), item('ok'), item('fail'), item('fail-2')]
    const firstFailure = new Error('forbidden')
    const progress: Array<[number, number]> = []

    const result = await runBatchSessionDelete({
      items: input,
      activeBotId: 'bot-a',
      activeSessionId: 'active',
      deleteOne: async (entry) => {
        await new Promise(resolve => setTimeout(resolve, entry.id === 'ok' ? 5 : 1))
        if (entry.id === 'fail') throw firstFailure
        if (entry.id === 'fail-2') throw new Error('second failure')
      },
      onProgress: (completed, total) => {
        progress.push([completed, total])
      },
    })

    expect(result.deleted.map(entry => entry.id)).toEqual(['ok', 'active'])
    expect(result.failed.map(entry => entry.id)).toEqual(['fail', 'fail-2'])
    expect(result.firstError).toBe(firstFailure)
    expect(result.aborted).toBe(false)
    expect(progress.map(([completed]) => completed)).toEqual([1, 2, 3, 4])
    expect(progress.at(-1)).toEqual([4, 4])
  })

  it('stops scheduling non-active and active deletions when workspace scope changes mid-batch', async () => {
    const input = [item('1'), item('2'), item('3'), item('active')]
    let current = true

    const result = await runBatchSessionDelete({
      items: input,
      activeBotId: 'bot-a',
      activeSessionId: 'active',
      concurrency: 1,
      isCurrentScope: () => current,
      deleteOne: async (entry) => {
        if (entry.id === '1') current = false
      },
    })

    expect(result.aborted).toBe(true)
    expect(result.deleted.map(entry => entry.id)).toEqual(['1'])
    expect(result.failed).toEqual([])
  })

  it('handles an active-only selection without scheduling non-active workers', async () => {
    const active = item('active')
    const progress: Array<[number, number]> = []
    const result = await runBatchSessionDelete({
      items: [active],
      activeBotId: 'bot-a',
      activeSessionId: 'active',
      deleteOne: async () => {},
      onProgress: (completed, total) => progress.push([completed, total]),
    })

    expect(result).toEqual({
      deleted: [active],
      failed: [],
      firstError: undefined,
      aborted: false,
    })
    expect(progress).toEqual([[1, 1]])
  })

  it('resolves cleanly for an empty selection', async () => {
    const deleteOne = vi.fn().mockResolvedValue(undefined)
    const result = await runBatchSessionDelete({
      items: [],
      isCurrentScope: () => true,
      deleteOne,
    })

    expect(deleteOne).not.toHaveBeenCalled()
    expect(result).toEqual({ deleted: [], failed: [], firstError: undefined, aborted: false })
  })
})
