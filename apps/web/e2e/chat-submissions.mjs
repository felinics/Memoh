// Run after a web build: node e2e/chat-submissions.mjs [dist]
// All resources, including Connect streams, are served from disk or fixtures.
import assert from 'node:assert/strict'
import { resolve } from 'node:path'
import { chromium } from 'playwright-core'

const dist = resolve(process.argv[2] ?? 'dist')
const origin = 'http://localhost'
const tenant = 'bd521dea-95d2-4810-8cfa-8eee6435fae0'
const id = '60d21dea-95d2-4010-8cfa-8eee6435fae0'
const settings = { providerId: 'provider', model: 'demo' }
const file = name => ({ name, mimeType: 'text/plain', buffer: Buffer.from(name) })

function envelope(data, flags = 0) {
  const body = Buffer.from(JSON.stringify(data))
  const header = Buffer.alloc(5)
  header[0] = flags
  header.writeUInt32BE(body.length, 1)
  return Buffer.concat([header, body])
}

async function run(browser, scenario) {
  const context = await browser.newContext({ locale: 'en-US', serviceWorkers: 'block' })
  const page = await context.newPage()
  page.setDefaultTimeout(6000)
  await page.addInitScript(({ tenant, settings }) => {
    sessionStorage.setItem('memoh.current_team_id', tenant)
    localStorage.setItem(`memoh:composer-pair:${JSON.stringify([tenant, 'user', 'default'])}`,
      JSON.stringify({ model_id: JSON.stringify([settings.providerId, settings.model]) }))
  }, { tenant, settings })
  const firstSend = scenario === 'recover'
  const system = scenario === 'system'
  const state = { conversationId: id, initialized: true, title: 'Original title', settings,
    revertClock: '2', headCommitIndex: '1', turnClock: '7', phase: 'running', turnOpen: true,
    canAppend: true, activeMessageId: '', pending: [{ messageId: 'queued', text: 'Next' }] }
  const ask = { askId: '3', questions: [{ id: 'mode', question: 'Which mode?', options: [{ label: 'Fast' }] }] }
  const uploads = []
  const sends = []
  const unexpected = []
  const observe = Promise.withResolvers()
  const upload = Promise.withResolvers()
  const reject = Promise.withResolvers()
  const button = name => page.getByRole('button', { name, exact: true })
  const editor = page.locator('[data-composer-card] textarea')
  const attach = name => page.locator('input[type=file]').first().setInputFiles(file(name))
  const chip = name => page.locator('[data-composer-card]').getByText(name, { exact: true })
  page.on('pageerror', error => unexpected.push(error.message))
  await context.route('**/*', async route => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin) return route.abort()
    if (request.resourceType() === 'document') return route.fulfill({ path: resolve(dist, 'index.html') })
    if (url.pathname.startsWith('/assets/')) return route.fulfill({ path: resolve(dist, url.pathname.slice(1)) })
    const method = url.pathname.split('/').at(-1)
    const json = value => route.fulfill({ json: value })
    switch (method) {
      case 'GetMe': return json({ user: { id: 'user', handle: 'user', locale: 'en', displayName: 'User' } })
      case 'ListMyTenants': return json({ items: [{ tenant: { id: tenant, slug: 'demo' }, member: { role: 'owner' } }] })
      case 'GetSiteMeta': return json({ capabilities: { authMethods: ['password'] } })
      case 'ListProviders': return json({ items: [{ id: settings.providerId, displayName: 'Demo', enabled: true,
        capabilities: { transport: 1 }, models: [{ id: settings.model }, { id: 'alternate' }], responses: { defaultModel: settings.model } }] })
      case 'GetConversation':
        if (firstSend) {
          // Binary ErrorDetail.code (field 1) of the missing conversation after a rejected first submission.
          const code = 'agentcore.session_not_found'
          const value = Buffer.from(`\x0a${String.fromCharCode(code.length)}${code}`).toString('base64')
          return route.fulfill({ status: 404, json: { code: 'not_found', details: [{ type: 'memoh.common.v1.ErrorDetail', value }] } })
        }
        return json({ state, items: [{ pos: { commitIndex: '1' }, user: { messageId: 'initial', text: 'Hello' } }],
          pendingAsks: system && !sends.length ? [ask] : [] })
      case 'GetConversationState': return json({ state })
      case 'Observe': {
        if (!system) await observe.promise
        return route.fulfill({ contentType: 'application/connect+json',
          body: Buffer.concat([envelope({ state }), envelope({}, 2)]) })
      }
      case 'WatchTurn': case 'StopTurn':
        unexpected.push(method)
        return route.fulfill({ contentType: 'application/connect+json', body: envelope({}, 2) })
      case 'UploadAttachment': {
        const { filename } = request.postDataJSON()
        uploads.push(filename)
        if (!firstSend) {
          state.title = 'Observed title'
          if (scenario === 'changed') state.turnClock = '8'
          if (scenario === 'revised') state.revertClock = '3'
          if (scenario === 'closed') state.canAppend = false
          observe.resolve()
          await upload.promise
        }
        return json({ attachment: { name: filename, storageKey: filename, kind: 'file', mimeType: 'text/plain' } })
      }
      case 'SubmitControl': {
        const control = request.postDataJSON()
        sends.push(control)
        if (firstSend) {
          await reject.promise
          return route.fulfill({ status: 400, json: { code: 'invalid_argument' } })
        }
        return json({ conversationId: id, messageId: control.messageId })
      }
      default: return json({})
    }
  })
  try {
    await page.goto(firstSend ? origin : `${origin}/@default/${id}`, { waitUntil: 'domcontentloaded' })
    await editor.waitFor()
    if (system) {
      await button('Model').getByText(settings.model, { exact: true }).waitFor()
      assert.equal(await button('Model').isDisabled(), true)
      await editor.fill('/model')
      await editor.press('Enter')
      assert.equal(await editor.inputValue(), '/model')
      await editor.fill('')
      await page.getByText('Fast', { exact: true }).click()
      await button('Submit').click()
      await button('Submit').waitFor({ state: 'detached' })
      assert.equal(sends[0].submitAskResponse.askId, '3')
      assert.equal(sends[0].submitAskResponse.expectedRevertClock, '2')
      assert.deepEqual(sends[0].submitAskResponse.answers.mode.answers, ['Fast'])
    } else {
      if (firstSend) {
        await button('Model').click()
        await page.getByText('alternate', { exact: true }).click()
        await button('Model').getByText('alternate', { exact: true }).waitFor()
      }
      await editor.fill('Text A')
      await attach('A.txt')
      const admission = firstSend || scenario === 'unchanged'
        ? page.waitForRequest(request => request.url().endsWith('/SubmitControl')) : undefined
      await button('Send').click()
      if (firstSend) {
        await admission
        await editor.fill('Text B')
        await attach('B.txt')
        await chip('B.txt').waitFor()
        reject.resolve()
        await button('Restore draft').click()
        for (const letter of ['A', 'B', 'A']) {
          await chip(`${letter}.txt`).waitFor()
          assert.equal(await editor.inputValue(), `Text ${letter}`)
          assert.equal(await chip(letter === 'A' ? 'B.txt' : 'A.txt').count(), 0)
          await button('Switch drafts').click()
        }
        await button('Send').click()
        await button('Restore draft').waitFor()
        assert.deepEqual(sends.map(({ input }) => [input.text, input.attachments.map(f => f.storageKey)]),
          [['Text A', ['A.txt']], ['Text B', ['B.txt']]])
        assert.equal(sends[0].input.model, 'alternate')
        assert.deepEqual(uploads, ['A.txt', 'B.txt'])
      } else {
        await page.getByText('Observed title', { exact: true }).first().waitFor()
        if (scenario === 'switch') {
          await button('New session').click()
          await page.waitForURL(`${origin}/`)
        }
        upload.resolve()
        if (scenario === 'unchanged') {
          await admission
          await chip('A.txt').waitFor({ state: 'detached' })
          assert.equal(sends[0].input.text, 'Text A')
          assert.equal(sends[0].input.attachments[0].storageKey, 'A.txt')
        } else {
          await page.getByText('Message not sent.', { exact: false }).waitFor()
          if (scenario === 'switch') {
            assert.equal(await editor.inputValue(), '')
            assert.equal(await chip('A.txt').count(), 0)
            await page.goBack()
            await page.waitForURL(`${origin}/@default/${id}`)
          }
          assert.equal(await editor.inputValue(), 'Text A')
          await chip('A.txt').waitFor()
          assert.equal(sends.length, 0)
        }
      }
    }
    if (system || scenario === 'unchanged') {
      assert.equal(sends.length, 1)
      assert.equal(sends[0].expectedTurnClock, '7')
      assert.equal(sends[0].conversationId, id)
    }
    assert.deepEqual(unexpected, [])
    console.log('PASS', scenario, { uploads, controls: sends.length })
  } finally {
    await context.close()
  }
}

const browser = await chromium.launch({ channel: process.env.CHROME_CHANNEL || 'chrome' })
try {
  for (const scenario of ['system', 'unchanged', 'changed', 'closed', 'revised', 'recover', 'switch']) await run(browser, scenario)
} finally {
  await browser.close()
}
