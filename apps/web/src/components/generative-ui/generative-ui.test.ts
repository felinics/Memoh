// @vitest-environment jsdom
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { createStateStore } from '@json-render/core'
import { createPinia, setActivePinia } from 'pinia'
import { describe, expect, it, vi } from 'vitest'
import { createApp, h, nextTick, ref } from 'vue'
import { createI18n } from 'vue-i18n'
import { provideChatInlinePromptSender, provideChatViewTarget } from '@/pages/home/composables/useChatViewContext'
import { generativeUiCatalog } from './catalog'
import ChatGenerativeUiBlock from './chat-generative-ui-block.vue'
import { resolveSafeExternalUrl } from './registry'
import { composeActionPrompt, IncrementalSpecCompiler } from './spec-stream'

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class ResizeObserver {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
}

vi.mock('vue-echarts', () => ({
  default: (props: { option?: { series?: unknown[] } }) => h('div', {
    'data-testid': 'gen-ui-vchart',
    'data-series-count': Array.isArray(props.option?.series) ? props.option.series.length : 0,
  }),
}))

function createTestI18n() {
  return createI18n({
    legacy: false,
    locale: 'en',
    messages: {
      en: {
        common: {
          copy: 'Copy',
          copied: 'Copied to clipboard',
          copyFailed: 'Failed to copy',
        },
        chat: {
          process: {
            generatingUi: 'Building this view',
          },
        },
      },
    },
  })
}

describe('IncrementalSpecCompiler', () => {
  it('holds back incomplete trailing JSONL lines while streaming and syncs /state patches', () => {
    const store = createStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const partial = [
      '{"op":"add","path":"/root","value":"main"}',
      '{"op":"add","path":"/state/count","value":3}',
      '{"op":"add","path":"/elements/main","value":{"type":"Card"',
    ].join('\n')

    const step1 = compiler.update(partial, true)
    expect(step1.patchCount).toBe(2)
    expect(step1.hasRenderableRoot).toBe(false)
    expect(store.get('/count')).toBe(3)

    store.set('/userNote', 'keep-me')

    const completed = `${partial},"props":{"title":"Summary"},"children":[]}}`
    const step2 = compiler.update(completed, false)
    expect(step2.patchCount).toBe(3)
    expect(step2.hasRenderableRoot).toBe(true)
    expect(step2.spec?.root).toBe('main')
    expect(store.get('/count')).toBe(3)
    expect(store.get('/userNote')).toBe('keep-me')
  })

  it('recovers 1-3 missing trailing closing brackets on completed lines without guessing malformed mid-line JSON', () => {
    const store = createStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const raw = [
      '{"op":"add","path":"/root","value":"offer"}',
      // Missing final `}` closing the outer RFC 6902 patch
      '{"op":"add","path":"/elements/offer","value":{"type":"Card","props":{"title":"Offer"},"children":[]}',
      // Unclosed quote / mid-line syntax error must NOT be guessed
      '{"op":"add","path":"/elements/broken","value":{"type":"Text","props":{"text":"unterminated}',
    ].join('\n')

    const snap = compiler.update(raw, false)
    expect(snap.hasRenderableRoot).toBe(true)
    expect(snap.patchCount).toBe(2)
    expect(snap.spec?.elements.offer?.type).toBe('Card')
    expect(snap.spec?.elements.broken).toBeUndefined()
  })

  it('infers a single unambiguous root on finalize when /root is omitted, never mid-stream', () => {
    const store = createStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const rawMissingRoot = [
      '{"op":"add","path":"/state/years","value":20}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["calc-card"]}}',
      '{"op":"add","path":"/elements/calc-card","value":{"type":"Card","props":{"title":"Loan Summary"},"slots":{"footer":["reset-btn"]},"children":["m-total"]}}',
      '{"op":"add","path":"/elements/m-total","value":{"type":"Metric","props":{"label":"Term","value":"20 yr"},"children":[]}}',
      '{"op":"add","path":"/elements/reset-btn","value":{"type":"Button","props":{"label":"Reset","variant":"outline"},"on":{"press":{"action":"setState","params":{"statePath":"/years","value":20}}},"children":[]}}',
    ].join('\n')

    // Mid-stream (`streaming = true`): must NOT guess root before finalize
    const midStream = compiler.update(`${rawMissingRoot}\n`, true)
    expect(midStream.hasRenderableRoot).toBe(false)
    expect(midStream.spec?.root).toBe('')

    // Finalized (`streaming = false`): single unreferenced top-level container `page` is inferred
    const finalized = compiler.update(rawMissingRoot, false)
    expect(finalized.hasRenderableRoot).toBe(true)
    expect(finalized.spec?.root).toBe('page')
  })

  it('leaves root unset on finalize when /root is omitted and multiple disconnected roots exist', () => {
    const store = createStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const disconnected = [
      '{"op":"add","path":"/elements/orphan-a","value":{"type":"Metric","props":{"label":"A","value":"1"},"children":[]}}',
      '{"op":"add","path":"/elements/orphan-b","value":{"type":"Metric","props":{"label":"B","value":"2"},"children":[]}}',
    ].join('\n')

    const finalized = compiler.update(disconnected, false)
    expect(finalized.hasRenderableRoot).toBe(false)
    expect(finalized.spec?.root).toBe('')
  })
})

describe('composeActionPrompt', () => {
  it('interpolates state pointers and flattens nested state fields when includeState is enabled', () => {
    const message = composeActionPrompt(
      {
        prompt: 'Deploy service {{service}} to {{env}}',
        includeState: true,
      },
      {
        service: 'billing-api',
        env: 'staging',
        cmp: { cpu: 8, cycle: 'year' },
      },
    )
    expect(message).toBe('Deploy service billing-api to staging\n- cmp.cpu: 8\n- cmp.cycle: year')
  })
})

function mountGenerativeUiBlock(
  code: string,
  onPrompt: (prompt: string) => Promise<void> = async () => {},
  initialStreaming = false,
) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const host = document.createElement('div')
  document.body.appendChild(host)
  const liveCode = ref(code)
  const liveStreaming = ref(initialStreaming)
  const app = createApp({
    setup() {
      const target = ref({ botId: 'bot-1', sessionId: 'sess-1', viewId: 'chat' })
      provideChatViewTarget(target)
      provideChatInlinePromptSender(onPrompt)
      return () => h(ChatGenerativeUiBlock, { code: liveCode.value, streaming: liveStreaming.value })
    },
  })
  app.use(pinia)
  app.use(createTestI18n())
  app.mount(host)
  return {
    host,
    liveCode,
    liveStreaming,
    cleanup() {
      app.unmount()
      host.remove()
    },
  }
}

describe('ChatGenerativeUiBlock integration', () => {
  it('recomputes official $math/$concat Metric live on Segmented toggle, unframes MetricReadout inside Card, and sends prompt', async () => {
    const sentPrompts: string[] = []

    const specLines = [
      '{"op":"add","path":"/root","value":"card"}',
      '{"op":"add","path":"/state/cycle","value":"month"}',
      '{"op":"add","path":"/state/cpu","value":4}',
      '{"op":"add","path":"/elements/card","value":{"type":"Card","props":{"title":"云服务器配置器","badge":"交互式估算"},"children":["seg","price-metric","chart"],"slots":{"footer":["submit-btn"]}}}',
      '{"op":"add","path":"/elements/seg","value":{"type":"Segmented","props":{"label":"计费周期","value":{"$bindState":"/cycle"},"options":[{"value":"month","label":"按月付费"},{"value":"year","label":"按年付费"}]},"children":[]}}',
      '{"op":"add","path":"/elements/price-metric","value":{"type":"Metric","props":{"label":"折后预估费用","value":{"$concat":["¥",{"$math":"multiply","a":{"$state":"/cpu"},"b":{"$cond":{"$state":"/cycle","eq":"year"},"$then":60,"$else":80}}]},"sub":"按月折算"},"children":[]}}',
      '{"op":"add","path":"/elements/chart","value":{"type":"Chart","props":{"type":"area","xAxis":["5 月","6 月"],"series":[{"name":"CPU","data":[30,45]}],"unit":"%"},"children":[]}}',
      '{"op":"add","path":"/elements/submit-btn","value":{"type":"Button","props":{"label":"确认配置","variant":"primary","fullWidth":true},"on":{"press":{"action":"sendPrompt","params":{"prompt":"确认 {{cycle}} 方案","includeState":true}}},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines, async (prompt: string) => {
      sentPrompts.push(prompt)
    })

    await nextTick()
    await nextTick()

    expect(host.textContent).toContain('云服务器配置器')
    expect(host.textContent).toContain('¥320')
    expect(host.querySelector('[data-testid="gen-ui-vchart"]')).toBeTruthy()
    // Exactly ONE outer SurfaceCard; inner MetricReadout is unframed (no bg-card box)
    expect(host.querySelectorAll('[data-slot="surface-card"]').length).toBe(1)
    const metricEl = host.querySelector('[data-slot="metric-readout"]')
    expect(metricEl).toBeTruthy()
    expect(metricEl?.className).not.toContain('bg-card')

    // Click "按年付费" in SegmentedControl -> live $math updates to 4 * 60 = ¥240
    const yearBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.trim() === '按年付费')
    expect(yearBtn).toBeTruthy()
    yearBtn!.click()
    await nextTick()
    await nextTick()

    expect(host.textContent).toContain('¥240')

    const confirmBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes('确认配置'))
    expect(confirmBtn).toBeTruthy()
    confirmBtn!.click()
    await nextTick()
    await Promise.resolve()

    expect(sentPrompts).toEqual(['确认 year 方案\n- cpu: 4'])

    cleanup()
  })

  it('renders bare-root unframed MetricReadout grid, borderless Chart, and @felinic/ui Table at full column width without outer SurfaceCard', async () => {
    const specLines = [
      '{"op":"add","path":"/root","value":"bare"}',
      '{"op":"add","path":"/elements/bare","value":{"type":"Stack","props":{"gap":"lg"},"children":["kpis","trend","tbl"]}}',
      '{"op":"add","path":"/elements/kpis","value":{"type":"Grid","props":{"columns":"2"},"children":["m1","m2"]}}',
      '{"op":"add","path":"/elements/m1","value":{"type":"Metric","props":{"label":"首年应付","value":"¥11,250"},"children":[]}}',
      '{"op":"add","path":"/elements/m2","value":{"type":"Metric","props":{"label":"节省金额","value":"¥3,750","status":"ok"},"children":[]}}',
      '{"op":"add","path":"/elements/trend","value":{"type":"Chart","props":{"type":"line","title":"月度趋势","xAxis":["1 月","2 月"],"series":[{"name":"访问","data":[10,20]}]},"children":[]}}',
      '{"op":"add","path":"/elements/tbl","value":{"type":"Table","props":{"title":"费用明细","columns":[{"key":"k","label":"项目"},{"key":"v","label":"金额","align":"right"}],"rows":[{"k":"全年原价","v":"¥15,000"}],"summary":{"k":"合计","v":"¥11,250"}},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines)

    await nextTick()
    await nextTick()

    const rootEl = host.querySelector('[data-generative-ui]')
    expect(rootEl?.className).toContain('w-full')
    expect(rootEl?.className).not.toContain('max-w-2xl')
    expect(host.querySelectorAll('[data-slot="surface-card"]').length).toBe(0)
    const metrics = [...host.querySelectorAll('[data-slot="metric-readout"]')]
    expect(metrics.length).toBe(2)
    for (const metric of metrics) {
      expect(metric.className).not.toContain('bg-card')
    }
    expect(host.querySelector('[data-testid="gen-ui-vchart"]')).toBeTruthy()
    expect(host.querySelector('[data-slot="table"]')).toBeTruthy()
    expect(host.querySelector('[data-slot="table-footer"]')?.textContent).toContain('¥11,250')
    expect(host.querySelectorAll('[data-genui-entering]').length).toBe(0)

    cleanup()
  })

  it('shows pre-root skeleton and height-animated status line while streaming, then collapses on completion', async () => {
    const { host, liveCode, liveStreaming, cleanup } = mountGenerativeUiBlock(
      '{"op":"add","path":"/root","value":"card"}\n',
      async () => {},
      true,
    )
    await nextTick()

    expect(host.querySelector('[data-generative-ui-skeleton]')).toBeTruthy()
    expect(host.querySelector('[data-generative-ui-status]')?.textContent).toContain('Building this view')

    liveCode.value += '{"op":"add","path":"/elements/card","value":{"type":"Card","props":{"title":"流式测试"},"children":["m"]}}\n'
    liveCode.value += '{"op":"add","path":"/elements/m","value":{"type":"Metric","props":{"label":"月供","value":"¥4,325"},"children":[]}}\n'
    liveStreaming.value = false
    await nextTick()
    await nextTick()

    expect(host.textContent).toContain('¥4,325')
    expect(host.querySelector('[data-generative-ui-skeleton]')).toBeNull()
    expect(host.querySelector('[data-generative-ui-status]')?.getAttribute('data-expanded')).toBe('false')

    cleanup()
  })

  it('renders side-by-side comparison Cards inside Grid at equal stretch height while still degrading nested inner Cards', async () => {
    const specLines = [
      '{"op":"add","path":"/root","value":"page"}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["cmp-grid"]}}',
      '{"op":"add","path":"/elements/cmp-grid","value":{"type":"Grid","props":{"columns":"2"},"children":["card-a","card-b"]}}',
      '{"op":"add","path":"/elements/card-a","value":{"type":"Card","props":{"title":"Option Alpha","badge":"Best overall","badgeTone":"success"},"slots":{"footer":["btn-a"]},"children":["m-a","note-a","nested-card"]}}',
      '{"op":"add","path":"/elements/m-a","value":{"type":"Metric","props":{"label":"Monthly Cost","value":"$29","sub":"Billed annually"},"children":[]}}',
      '{"op":"add","path":"/elements/note-a","value":{"type":"Text","props":{"text":"Includes automated daily backups and multi-region failover."},"children":[]}}',
      '{"op":"add","path":"/elements/nested-card","value":{"type":"Card","props":{"title":"Inner Section"},"children":["inner-text"]}}',
      '{"op":"add","path":"/elements/inner-text","value":{"type":"Text","props":{"text":"Degrades without nesting another SurfaceCard."},"children":[]}}',
      '{"op":"add","path":"/elements/btn-a","value":{"type":"Button","props":{"label":"View Alpha Docs","variant":"outline","size":"sm"},"on":{"press":{"action":"openUrl","params":{"url":"https://docs.example.com/alpha"}}},"children":[]}}',
      '{"op":"add","path":"/elements/card-b","value":{"type":"Card","props":{"title":"Option Beta","badge":"Budget pick","badgeTone":"info"},"slots":{"footer":["btn-b"]},"children":["m-b"]}}',
      '{"op":"add","path":"/elements/m-b","value":{"type":"Metric","props":{"label":"Monthly Cost","value":"$14","sub":"Single region"},"children":[]}}',
      '{"op":"add","path":"/elements/btn-b","value":{"type":"Button","props":{"label":"View Beta Docs","variant":"outline","size":"sm"},"on":{"press":{"action":"openUrl","params":{"url":"https://docs.example.com/beta"}}},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines)

    await nextTick()
    await nextTick()

    // Two sibling SurfaceCards in Grid; inner nested Card degraded to plain div (not a 3rd SurfaceCard)
    const cards = [...host.querySelectorAll('[data-slot="surface-card"]')]
    expect(cards.length).toBe(2)
    for (const card of cards) {
      expect(card.className).toContain('h-full')
      expect(card.className).toContain('flex-col')
      expect(card.className).toContain('gap-5')
    }
    const footers = cards.map(card => card.lastElementChild)
    for (const footer of footers) {
      expect(footer?.className).toContain('mt-auto')
    }
    expect(host.textContent).toContain('Degrades without nesting another SurfaceCard.')

    cleanup()
  })

  it('allows http(s) URLs in openUrl, rejects unsafe schemes, and keeps openUrl/setState enabled while streaming disables sendPrompt', async () => {
    expect(resolveSafeExternalUrl('https://example.com/pricing?tier=pro')).toBe('https://example.com/pricing?tier=pro')
    expect(resolveSafeExternalUrl('http://example.org/reference')).toBe('http://example.org/reference')
    expect(resolveSafeExternalUrl('javascript:alert(1)')).toBeNull()
    expect(resolveSafeExternalUrl('JAVASCRIPT:alert(1)')).toBeNull()
    expect(resolveSafeExternalUrl('data:text/html,<script>alert(1)</script>')).toBeNull()
    expect(resolveSafeExternalUrl('file:///etc/passwd')).toBeNull()
    expect(resolveSafeExternalUrl('/relative/path')).toBeNull()

    const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
    const sentPrompts: string[] = []

    const specLines = [
      '{"op":"add","path":"/root","value":"actions-row"}',
      '{"op":"add","path":"/state/tier","value":"starter"}',
      '{"op":"add","path":"/elements/actions-row","value":{"type":"Stack","props":{"gap":"md"},"children":["tier-readout","btn-safe","btn-js","btn-state","btn-prompt"]}}',
      '{"op":"add","path":"/elements/tier-readout","value":{"type":"Text","props":{"text":{"$template":"Tier: ${/tier}"}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-safe","value":{"type":"Button","props":{"label":"Open HTTPS","variant":"outline"},"on":{"press":{"action":"openUrl","params":{"url":"https://vendor.example.com/plans"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-js","value":{"type":"Button","props":{"label":"Open Unsafe","variant":"outline"},"on":{"press":{"action":"openUrl","params":{"url":"javascript:alert(1)"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-state","value":{"type":"Button","props":{"label":"Switch Tier","variant":"secondary"},"on":{"press":{"action":"setState","params":{"statePath":"/tier","value":"growth"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-prompt","value":{"type":"Button","props":{"label":"Ask Followup","variant":"primary"},"on":{"press":{"action":"sendPrompt","params":{"prompt":"Compare {{tier}} limits"}}},"children":[]}}',
    ].join('\n')

    const { host, liveStreaming, cleanup } = mountGenerativeUiBlock(
      `${specLines}\n`,
      async (prompt: string) => {
        sentPrompts.push(prompt)
      },
      true,
    )

    await nextTick()
    await nextTick()

    const findButton = (label: string) =>
      [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes(label)) as HTMLButtonElement | undefined

    const safeBtn = findButton('Open HTTPS')
    const unsafeBtn = findButton('Open Unsafe')
    const stateBtn = findButton('Switch Tier')
    const promptBtn = findButton('Ask Followup')

    expect(safeBtn?.disabled).toBe(false)
    expect(unsafeBtn?.disabled).toBe(false)
    expect(stateBtn?.disabled).toBe(false)
    expect(promptBtn?.disabled).toBe(true)

    // While still streaming: openUrl (https) and setState work; javascript: is silently rejected
    safeBtn!.click()
    unsafeBtn!.click()
    stateBtn!.click()
    await nextTick()
    await Promise.resolve()

    expect(openSpy).toHaveBeenCalledTimes(1)
    expect(openSpy).toHaveBeenCalledWith('https://vendor.example.com/plans', '_blank', 'noopener,noreferrer')
    expect(host.textContent).toContain('Tier: growth')
    expect(sentPrompts).toEqual([])

    // Once streaming finishes, sendPrompt button re-enables and dispatches updated state
    liveStreaming.value = false
    await nextTick()
    await nextTick()

    expect(promptBtn?.disabled).toBe(false)
    promptBtn!.click()
    await nextTick()
    await Promise.resolve()

    expect(sentPrompts).toEqual(['Compare growth limits'])

    openSpy.mockRestore()
    cleanup()
  })
})

describe('Catalog ↔ Go prompt contract alignment', () => {
  it('documents every catalog component and custom action in generative_ui.md', () => {
    const promptPath = resolve(
      __dirname,
      '../../../../../internal/agent/tool/prompts/generative_ui.md',
    )
    const goPrompt = readFileSync(promptPath, 'utf8')

    for (const componentName of generativeUiCatalog.componentNames) {
      expect(goPrompt).toContain(`\`${componentName}\`:`)
    }
    for (const actionName of generativeUiCatalog.actionNames) {
      expect(goPrompt).toContain(`\`${actionName}\`:`)
    }
  })
})
