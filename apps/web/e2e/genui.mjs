// Run against the Web dev server: pnpm --filter @memohai/web check:genui http://127.0.0.1:8082
import assert from 'node:assert/strict'
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import { resolve } from 'node:path'
import { chromium } from 'playwright-core'

const url = new URL('/e2e/genui.html', process.argv[2] ?? 'http://127.0.0.1:8082')
const output = resolve(process.argv[3] ?? '.cache/genui')
const guide = await readFile(new URL('../../../internal/agent/tool/prompts/generative_ui.md', import.meta.url), 'utf8')
const samples = [...guide.matchAll(/<example>\s*([`]{3}spec[\s\S]*?[`]{3})\s*<\/example>/g)].map(match => match[1])
const components = [...guide.split('### Available components')[1].split('### Available actions')[0]
  .matchAll(/^- `(\w+)`:/gm)].map(match => match[1])
assert.equal(samples.length, 5)
await mkdir(output, { recursive: true })
const browser = await chromium.launch({ channel: process.env.CHROME_CHANNEL || 'chrome' })
const page = await browser.newPage({ viewport: { width: 860, height: 940 }, reducedMotion: 'reduce' })
page.setDefaultTimeout(12000)
const errors = []
page.on('pageerror', error => errors.push(error.message))
page.on('console', message => {
  if (message.type() === 'error') errors.push(message.text())
})
const message = (key, content, isStreaming = false, readOnly = false) =>
  page.evaluate(data => window.renderMessage(data), { key, content, isStreaming, readOnly })
const capture = name => page.locator('main').screenshot({ path: resolve(output, name + '.png') })
const visible = text => page.getByText(text, { exact: true }).waitFor()

async function checkStateReplay() {
  const patch = (path, value, op = 'add') => JSON.stringify({ op, path, value }) + '\n'
  const form = (state, fields, label, prompt) => ({
    root: 'form', state,
    elements: {
      form: { type: 'Stack', children: [...Object.keys(fields), 'send'] },
      ...fields,
      send: { type: 'Button', props: { label }, on: { press: { action: 'sendPrompt', params: { prompt, includeState: true } } } },
    },
  })
  const stream = ({ root, state, elements }) =>
    '```spec\n' + patch('/root', root) + patch('/state', state) + patch('/elements', elements)
  const submit = label => page.getByRole('button', { name: label, exact: true }).click()
  const start = await page.evaluate(() => window.sent.length)

  // A legacy dotted path addresses a nested field. A JSON Pointer can contain a literal dot.
  const customer = form({ customer: { name: 'Lina' } }, {
    name: { type: 'Input', props: { label: 'Customer', value: { path: 'customer.name' } } },
  }, 'Send customer', 'Customer: {{/customer/name}}')
  await message(8, '```json-render\n' + JSON.stringify(customer) + '\n```')
  const name = page.getByRole('textbox', { name: 'Customer' })
  const initialName = await name.inputValue()
  await name.fill('Anna')
  await submit('Send customer')

  const settings = stream(form({ 'v1.0': 10, tier: 'basic' }, {
    version: { type: 'Input', props: { label: 'Version', type: 'number', value: { $bindState: '/v1.0' } } },
    tier: { type: 'Select', props: { label: 'Tier', value: { $bindState: '/tier' }, options: [
      { label: 'Basic', value: 'basic' }, { label: 'Pro', value: 'pro' },
    ] } },
  }, 'Send settings', 'Version {{/v1.0}}, tier {{/tier}}'))
  await message(9, settings, true)
  const version = page.getByRole('textbox', { name: 'Version' })
  const initialVersion = await version.inputValue()
  await version.fill('12.5')
  await page.getByRole('combobox', { name: 'Tier' }).click()
  await page.getByRole('option', { name: 'Pro' }).click()
  await message(9, settings + patch('/state', { 'v1.0': 20, tier: 'basic' }, 'replace') + '```')
  await submit('Send settings')

  const replaced = stream(form({ a: 'old', b: 'obsolete' }, {}, 'Send replacement', 'State'))
  await message(10, replaced + patch('/state', { a: 'new' }, 'replace') + '```')
  await submit('Send replacement')
  const list = stream(form({ list: ['first', 'second'] }, {}, 'Send list', 'List: {{/list}}'))
  await message(11, list + patch('/state/list/-', 'third') + patch('/state/list/0', undefined, 'remove') + '```')
  await submit('Send list')

  // The preview must describe the values at the send step of a compound action.
  const order = form({ qty: 1 }, {}, 'Send order', 'Order {{qty}} units.')
  const { on } = order.elements.send
  on.press = [{ action: 'setState', params: { statePath: '/qty', value: 5 } }, on.press]
  await message(12, stream(order) + '```')
  const orderButton = page.getByRole('button', { name: 'Send order' })
  const orderTitle = await orderButton.getAttribute('title')
  await orderButton.click()

  const sent = await page.evaluate(index => window.sent.slice(index), start)
  assert.deepEqual({ initialName, initialVersion, orderTitle, sent }, {
    initialName: 'Lina', initialVersion: '10', orderTitle: 'Order 5 units.',
    sent: ['Customer: Anna', 'Version 12.5, tier pro', 'State\n- a: new', 'List: ["second","third"]', 'Order 5 units.'],
  })
  return { initialName, initialVersion, orderTitle, sent }
}

try {
  await page.goto(url.href)
  await page.waitForFunction(() => !!window.renderMessage)
  assert.deepEqual((await page.evaluate(() => window.components)).sort(), components.sort())
  const [calc, comparison, chart, steps, diagram] = samples
  const plan = JSON.parse(await readFile(new URL('./tabs-fixture.json', import.meta.url), 'utf8'))
  await message(1, calc.slice(0, calc.indexOf('/state')), true)
  await page.locator('[data-generative-ui-skeleton]').waitFor()
  const partial = calc.slice(0, -3)
  await message(1, partial, true)
  await visible('$135')
  const follow = page.getByRole('button', { name: 'Check shipping weight' })
  assert.ok(await follow.isDisabled())
  await page.getByRole('slider').press('ArrowRight')
  await page.getByText('200g Matte').click()
  await visible('$213')
  await visible('Cost Breakdown')
  const overwrite = '{"op":"replace","path":"/state/copies","value":100}\n'
  await message(1, partial + overwrite + '```')
  await page.locator('[data-generative-ui-status]').waitFor({ state: 'detached' })
  await visible('$213')
  await follow.click()
  const expected = 'Estimate carton count and shipping weight for 600 copies (stock rate 0.28).'
  await page.waitForFunction(() => window.sent.length > 0)
  assert.deepEqual(await page.evaluate(() => window.sent), [expected])
  assert.equal(await follow.getAttribute('title'), expected)
  await capture('calculator')
  await page.getByText('Reset to 500 pcs').click()
  await visible('$185')
  await message(2, calc, false, true)
  await visible('$135')
  assert.ok(await follow.isDisabled())
  await message(1, calc)
  await visible('$185')
  await message(3, comparison)
  await page.getByText('Linux driver verification').click()
  await page.getByText(/Prefer eSCL/).waitFor()
  assert.equal(await page.locator('tbody tr').count(), 4)
  await capture('comparison')
  await message(4, chart)
  await page.locator('canvas').waitFor()
  await visible('Quarterly Signups')
  await visible('Acquisition by Channel')
  await capture('chart')
  await page.setViewportSize({ width: 390, height: 844 })
  await message(31, steps)
  await page.locator('[aria-current="step"]').getByText(/Batch-verify/).waitFor()
  await capture('steps')
  await message(32, diagram)
  await page.getByRole('img', { name: 'Host process containing RPC bridge and isolated worker' }).waitFor()
  await visible('RPC Bridge')
  await capture('diagram')
  await message(33, '```json-render\n' + JSON.stringify({
    root: 'services', elements: { services: { type: 'StatusList', props: { items: [
      { label: 'Sync', status: 'ok', value: 'Ready' },
    ] } } },
  }) + '\n```')
  await visible('Ready')
  await message(5, plan)
  await page.getByText(/Mirror new writes/).waitFor()
  await page.getByRole('tab', { name: /Backfill/ }).click()
  await page.getByText(/Batch-verify/).waitFor()
  await capture('tabs')
  await message(6, '```spec\n{"invalid":true')
  await page.locator('[data-genui-fallback]').waitFor()
  await message(5, plan)
  await page.getByText(/Batch-verify/).waitFor()
  await message(3, comparison)
  await page.getByText(/Prefer eSCL/).waitFor()
  const legacy = {
    root: 'container',
    state: { details: false },
    elements: {
      container: { type: 'Stack', slots: { default: ['toggle', 'body', 'blocked'] } },
      toggle: { type: 'Switch', props: { label: 'Details', checked: { $bindState: '/details' } } },
      body: { type: 'Text', props: { text: 'Details visible' }, visible: { $state: '/details', eq: true } },
      blocked: { type: 'Button', props: { label: 'Invalid command' }, on: { click: { action: 'sendPrompt', params: { prompt: '/new' } } } },
    },
  }
  await message(7, '```json-render\n' + JSON.stringify(legacy).slice(0, -1) + '\n```')
  await visible('Details')
  assert.equal(await page.getByText('Details visible').count(), 0)
  await page.getByRole('switch').click()
  await visible('Details visible')
  assert.ok(await page.getByRole('button', { name: 'Invalid command' }).isDisabled())
  assert.deepEqual(await page.evaluate(() => window.sent), [expected])
  const stateReplay = await checkStateReplay()
  assert.deepEqual(errors, [])
  await writeFile(resolve(output, 'report.json'), JSON.stringify({ components, samples: samples.length, expected, stateReplay, errors }, null, 2))
  console.log('Generative UI replay passed:', output)
} finally {
  await browser.close()
}
