// @vitest-environment jsdom
import { createApp, nextTick } from 'vue'
import { describe, expect, it, vi } from 'vitest'
import HtmlPreview from './index.vue'

vi.mock('@/store/settings', () => ({
  useSettingsStore: () => ({
    theme: 'default',
    resolvedColorMode: 'light',
    uiFontStack: 'system-ui, sans-serif',
    uiFontSizePx: 14,
    codeFontStack: 'monospace',
    codeFontSizePx: 13,
  }),
}))

describe('HTML preview', () => {
  it('sets a single, already themed srcdoc for the initial navigation', async () => {
    const host = document.createElement('div')
    document.body.append(host)
    const app = createApp(HtmlPreview, { content: '<main>Project</main>' })
    const writes = vi.spyOn(HTMLIFrameElement.prototype, 'srcdoc', 'set')
    try {
      app.mount(host)
      await nextTick()
      expect(writes).toHaveBeenCalledOnce()
      const frame = host.querySelector('iframe')!
      expect(frame.srcdoc).toContain('color-scheme: light')
      expect(frame.srcdoc).toContain('<main>Project</main>')
      expect(frame.getAttribute('sandbox')).toBe('')
      expect(frame.getAttribute('referrerpolicy')).toBe('no-referrer')
    } finally {
      app.unmount()
      host.remove()
      writes.mockRestore()
    }
  })
})
