// @vitest-environment happy-dom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { writePrivateClipboard } from './connectClipboard'

const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard')
const originalClipboardItem = Object.getOwnPropertyDescriptor(globalThis, 'ClipboardItem')

afterEach(() => {
  if (originalClipboard) {
    Object.defineProperty(navigator, 'clipboard', originalClipboard)
  } else {
    Reflect.deleteProperty(navigator, 'clipboard')
  }
  if (originalClipboardItem) {
    Object.defineProperty(globalThis, 'ClipboardItem', originalClipboardItem)
  } else {
    Reflect.deleteProperty(globalThis, 'ClipboardItem')
  }
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('writePrivateClipboard', () => {
  it('starts deferred ClipboardItem write synchronously before async preflight completes without touching DOM', async () => {
    let resolveProduce!: (value: string) => void
    const producePromise = new Promise<string>((resolve) => {
      resolveProduce = resolve
    })

    let writtenText = ''
    let writeStartedSynchronously = false
    class MockClipboardItem {
      readonly items: Record<string, Promise<Blob>>
      constructor(items: Record<string, Promise<Blob>>) {
        this.items = items
      }
    }
    const write = vi.fn<(items: MockClipboardItem[]) => Promise<void>>(async (items) => {
      writeStartedSynchronously = true
      const blob = await items[0].items['text/plain']
      writtenText = await blob.text()
    })

    Object.defineProperty(globalThis, 'ClipboardItem', { value: MockClipboardItem, configurable: true })
    Object.defineProperty(navigator, 'clipboard', { value: { write }, configurable: true })

    const controller = new AbortController()
    const resultPromise = writePrivateClipboard(() => producePromise, controller.signal)

    expect(writeStartedSynchronously).toBe(true)
    expect(write).toHaveBeenCalledTimes(1)
    expect(document.body.childElementCount).toBe(0)

    resolveProduce('secret-setup-command')
    expect(await resultPromise).toBe('copied')
    expect(writtenText).toBe('secret-setup-command')
    expect(document.body.innerHTML).toBe('')
  })

  it('aborts cleanly during pending preflight without writing to clipboard', async () => {
    let resolveProduce!: (value: string) => void
    const producePromise = new Promise<string>((resolve) => {
      resolveProduce = resolve
    })

    class MockClipboardItem {
      readonly items: Record<string, Promise<Blob>>
      constructor(items: Record<string, Promise<Blob>>) {
        this.items = items
      }
    }
    const write = vi.fn<(items: MockClipboardItem[]) => Promise<void>>(async (items) => {
      await items[0].items['text/plain']
    })

    Object.defineProperty(globalThis, 'ClipboardItem', { value: MockClipboardItem, configurable: true })
    Object.defineProperty(navigator, 'clipboard', { value: { write }, configurable: true })

    const controller = new AbortController()
    const resultPromise = writePrivateClipboard(() => producePromise, controller.signal)
    controller.abort()
    resolveProduce('late-secret')

    expect(await resultPromise).toBe('aborted')
    expect(document.body.innerHTML).toBe('')
  })

  it('returns unavailable without textarea or execCommand fallback when Clipboard API is absent', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true })
    const execSpy = vi.fn<() => boolean>()
    Object.defineProperty(document, 'execCommand', { value: execSpy, configurable: true })

    const produce = vi.fn<() => Promise<string>>(async () => 'never-called')
    const result = await writePrivateClipboard(produce, new AbortController().signal)

    expect(result).toBe('unavailable')
    expect(produce).not.toHaveBeenCalled()
    expect(execSpy).not.toHaveBeenCalled()
    expect(document.body.querySelector('textarea')).toBeNull()
    expect(document.body.innerHTML).toBe('')
  })
})
