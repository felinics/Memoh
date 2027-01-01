import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { once } from 'node:events'
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { resolve } from 'node:path'
import { promisify } from 'node:util'

// Exercise the packaged Swift and Kotlin decoders against the same read-only history.
const runner = resolve(process.argv[2])
const conversationId = '00000000-0000-4000-8000-000000000001'
const replies = {
  GetMe: { user: { id: '00000000-0000-4000-8000-000000000004' } },
  ListMyTenants: { items: [{ tenant: { id: '00000000-0000-4000-8000-000000000002' } }] },
  GetConversation: {
    state: { conversationId, initialized: true, turnClock: '1', headCommitIndex: '4' },
    items: [
      { pos: { commitIndex: '1' }, externalEvent: {
        source: 'execution', eventId: 'exec_same', text: 'inspect',
        attachments: [{ kind: 'file', name: 'log.txt', mimeType: 'text/plain', storageKey: 'logs/1', sizeBytes: '9007199254740993' }],
      } },
      { pos: { commitIndex: '2' }, externalEvent: {
        source: 'execution', eventId: 'exec_same',
        attachments: [{ kind: 'image', url: 'data:image/png;base64,iVBORw0KGgo=' }],
      } },
      { pos: { commitIndex: '3' }, externalEvent: { source: 'webhook', text: 'legacy' } },
      { pos: { commitIndex: '4' }, finalText: 'answer' },
    ],
  },
}

const calls = []
const server = createServer((request, response) => {
  request.resume()
  const method = request.url.split('/').at(-1)
  calls.push(method)
  response.writeHead(Object.hasOwn(replies, method) ? 200 : 404, { 'Content-Type': 'application/json' })
  response.end(JSON.stringify(replies[method]))
})
const scratch = mkdtempSync(resolve(tmpdir(), 'chat-external-'))
try {
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  const args = [`http://127.0.0.1:${server.address().port}`, '--external', resolve(scratch, 'marker')]
  const java = process.env.JAVA_HOME ? resolve(process.env.JAVA_HOME, 'bin/java') : 'java'
  for (const [exe, ...options] of [
    [resolve(runner, 'smoke')],
    [java, '--enable-native-access=ALL-UNNAMED', '-Djava.library.path=' + runner, '-cp',
      resolve(runner, 'smoke.jar') + ':' + resolve(runner, 'deps/*'), 'org.memoh.client.SmokeKt'],
  ]) {
    writeFileSync(args[2], 'present')
    await promisify(execFile)(exe, [...options, ...args], { timeout: 10000 })
    assert.deepEqual(calls.splice(0), ['GetMe', 'ListMyTenants', 'GetConversation'])
  }
} finally {
  server.close()
  rmSync(scratch, { recursive: true, force: true })
}
