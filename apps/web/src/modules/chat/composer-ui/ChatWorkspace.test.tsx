// @vitest-environment happy-dom
import { QueryClientProvider } from '@tanstack/react-query'
import { useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { getAuthRequestVersion, runTeamSwitchHooks } from '@/data/sync/auth-session'
import { appQueryClient } from '@/data/sync/query-client'
import { CURRENT_USER_QUERY_KEY } from '@/data/sync/query-keys'
import { setCurrentTeamId } from '@/data/v2'
import {
  useDeleteWorkspaceMutation, useDisableWorkspaceMutation, useEnableWorkspaceMutation, workspaceKeys,
} from '@/data/workspaces/workspaces.queries'
import { useChatTurn, validWorkingDirectory, type ChatDraft } from '@/data/chat/chatTurn'
import { safeSessionGet, safeSessionRemove } from '@/infra/tab-storage'
import { preloadLocale } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { getDraftParts, missingDraftRecovery, updateDraft, useDraftParts } from '../composer/useComposerDrafts'
import { useChatWorkspace } from './ChatWorkspace'
import { ConversationComposer } from './ConversationComposer'
import { PendingChatActions } from './PendingChatActions'

const rpc = vi.hoisted(() => ({
  uploadAttachment: vi.fn(), submitControl: vi.fn(), getConversation: vi.fn(), observe: vi.fn(), watchTurn: vi.fn(),
  listWorkspaces: vi.fn(), getWorkspace: vi.fn(), browseDirectory: vi.fn(),
  disableWorkspace: vi.fn(), enableWorkspace: vi.fn(), deleteWorkspace: vi.fn(),
}))
vi.mock('@/data/chat/chatCatalog', () => ({
  useChatCatalog: () => ({ data: [{ slug: model.model, providerId: model.providerId, name: 'Model', providerName: 'Provider' }] }),
}))
vi.mock('@/shared/feedback/toast-error', async importOriginal => ({
  ...await importOriginal<typeof import('@/shared/feedback/toast-error')>(),
  toastApiError: vi.fn(),
}))
vi.mock('@/shared/routing/mobile-layer', () => ({ useChatPicker: () => useState(false) }))
vi.mock('@/data/v2', async importOriginal => ({
  ...await importOriginal<typeof import('@/data/v2')>(),
  chatClient: rpc, chatStreamClient: rpc, workspaceClient: rpc,
}))

const model = { providerId: 'provider', model: 'model' }
const machine = { id: 'machine', name: 'Laptop', lifecycle: 1, environment: { availability: 1, files: true } }
const binding = { workspaceId: machine.id, workingDirectory: './repo' }
const session = { tenantId: 'team', userId: 'member', conversationId: 'chat', resume: false }
const drafts = new Map<string, ChatDraft>()
const draftKey = JSON.stringify([session.tenantId, session.userId, session.conversationId])
const controlKey = `memoh:chat:${session.userId}:${session.tenantId}:${session.conversationId}:control`
let root: Root

function Composer({ resume, id }: { resume: boolean; id: string }) {
  const chat = { ...session, resume, conversationId: id }
  const turn = useChatTurn(chat, drafts, () => {})
  const workspace = useChatWorkspace(chat, turn, turn.busy)
  const { files } = useDraftParts(workspace.draftKey)
  return (
    <>
      {workspace.notice}
      {workspace.trigger}
      {turn.upload.isPending && <span>Uploading</span>}
      {turn.uploadConflict && <span>Upload conflict</span>}
      <PendingChatActions turn={turn} />
      <button onClick={() => workspace.editDraft('')}>Clear</button>
      <button disabled={turn.busy || workspace.invalid || workspace.checking}
        onClick={() => void turn.send(turn.history.data ?? { ...model, ...workspace.draft }, files.map(item => item.file), workspace.canSubmit, () => {
          workspace.clearDraftWorkspace()
          updateDraft(workspace.draftKey, { files: [] })
        })}>Send</button>
    </>
  )
}

beforeEach(async () => {
  await preloadLocale('en')
  setCurrentTeamId(session.tenantId)
  appQueryClient.setQueryData(CURRENT_USER_QUERY_KEY, { id: session.userId })
  drafts.set(session.conversationId, { draft: 'hello', unconfirmed: [] })
  rpc.disableWorkspace.mockResolvedValue({ workspace: { ...machine, lifecycle: 2 } })
  rpc.enableWorkspace.mockResolvedValue({ workspace: machine })
  rpc.deleteWorkspace.mockResolvedValue({})
  rpc.getWorkspace.mockResolvedValue({ workspace: machine })
  rpc.listWorkspaces.mockResolvedValue({ items: [machine] })
  rpc.browseDirectory.mockResolvedValue({ entries: [{ name: 'repo', path: binding.workingDirectory, isDir: true }] })
  rpc.getConversation.mockResolvedValue({
    state: { conversationId: session.conversationId, settings: { ...model, ...binding }, turnClock: 4n,
      revertClock: 0n, headCommitIndex: 2n, turnOpen: false, activeMessageId: '', pending: [] },
    items: [], pendingAsks: [], recordedMessageIds: [],
  })
  // Keep the streams open; this test inspects admission, not settlement.
  const stream = { async *[Symbol.asyncIterator]() { yield await new Promise<never>(() => {}) } }
  rpc.observe.mockReturnValue(stream)
  rpc.watchTurn.mockReturnValue(stream)
  rpc.submitControl.mockImplementation(({ conversationId, messageId }) => Promise.resolve({ conversationId, messageId }))
  root = createRoot(document.body.appendChild(document.createElement('div')))
})

afterEach(() => {
  root.unmount()
  document.body.replaceChildren()
  appQueryClient.clear()
  updateDraft(draftKey, { files: [], saved: [], workspace: undefined })
  drafts.clear()
  setCurrentTeamId('')
  safeSessionRemove(controlKey)
  vi.clearAllMocks()
})

function show(resume = false, id = session.conversationId) {
  root.render(<QueryClientProvider client={appQueryClient}><Composer key={id} resume={resume} id={id} /></QueryClientProvider>)
}

function remount(resume = false) {
  root.unmount()
  root = createRoot(document.body.appendChild(document.createElement('div')))
  show(resume)
}

function button(label: string) {
  return [...document.querySelectorAll('button')].find(item => item.textContent?.trim() === label)
}

// Menu rows carry their status as trailing text ("LaptopOnline").
function menuItem(label: string) {
  return [...document.querySelectorAll<HTMLElement>('[role=menuitem]')].find(item => item.textContent?.trim().startsWith(label))
}

function enabled(element: HTMLElement | undefined) {
  return !!element && !(element as HTMLButtonElement).disabled && element.getAttribute('aria-disabled') !== 'true'
}

async function click(label: string) {
  const element = () => button(label) ?? menuItem(label)
  await vi.waitFor(() => expect(enabled(element())).toBe(true))
  element()!.click()
}

async function closeMenu() {
  await vi.waitFor(() => expect(document.querySelector('[role=menu]')).toBeTruthy())
  document.querySelector<HTMLElement>('[aria-haspopup=menu][aria-expanded=true]')!.click()
  await vi.waitFor(() => expect(document.querySelector('[role=menu]')).toBeNull())
}

it('validates the raw UTF-8 byte length without stripping whitespace or accepting NUL', () => {
  for (const path of ['', ' \t\n', 'dir\0x', '\u0085', ' \u0085\u3000', 'x\ud800', '\udc00', 'x'.repeat(4097), 'é'.repeat(2048) + ' ']) {
    expect(validWorkingDirectory(path)).toBe(false)
  }
  for (const path of ['.', ' path ', '😀'.repeat(1024), '\ufeff', 'x'.repeat(4096), 'é'.repeat(2048)]) expect(validWorkingDirectory(path)).toBe(true)
})

it('picks a machine from the menu, browses from its root and binds it only on first input', async () => {
  show()
  await click('Workspace')
  await click('Laptop')
  await vi.waitFor(() => expect(button('Laptop · .')).toBeTruthy())
  expect(rpc.browseDirectory).not.toHaveBeenCalled()
  await click('Laptop · .')
  await click('repo')
  expect(rpc.browseDirectory).toHaveBeenCalledWith({ workspaceId: machine.id, path: '.' },
    expect.objectContaining({ headers: { 'X-Memoh-Tenant-ID': session.tenantId } }))
  await vi.waitFor(() => expect(button('Laptop · ./repo')).toBeTruthy())
  expect(rpc.submitControl).not.toHaveBeenCalled()
  await click('Send')
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledWith(expect.objectContaining({
    expectedTurnClock: 0n, action: { case: 'input', value: { text: 'hello', attachments: [], ...model, ...binding } },
  }), expect.anything()))
})

it('picks a machine from a later page and starts over from the first page', async () => {
  const other = { ...machine, id: 'other', name: 'Desktop' }
  rpc.listWorkspaces.mockImplementation(({ pageToken }) => Promise.resolve(pageToken
    ? { items: [other], prevPageToken: 'first' } : { items: [machine], nextPageToken: 'second' }))
  rpc.getWorkspace.mockResolvedValue({ workspace: other })
  show()
  await click('Workspace')
  await click('Next')
  await click('Desktop')
  await vi.waitFor(() => expect(button('Desktop · .')).toBeTruthy())
  await click('Desktop · .')
  await vi.waitFor(() => expect(enabled(menuItem('Next'))).toBe(true))
  expect(menuItem('Laptop')).toBeTruthy()
  expect(menuItem('Desktop')).toBeTruthy()
})

it('omits workspace settings on unbound input', async () => {
  show()
  await click('Send')
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0].action.value).toStrictEqual({ text: 'hello', attachments: [], ...model })
})

it('never repeats a saved workspace or model on later inputs', async () => {
  show(true)
  await click('Send')
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0].expectedTurnClock).toBe(4n)
  expect(rpc.submitControl.mock.calls[0][0].action).toStrictEqual({ case: 'input', value: { text: 'hello', attachments: [] } })
})

it.each([false, true])('projects saved settings and sends an idle config (clear: %s)', async clear => {
  rpc.browseDirectory.mockResolvedValue({ parentPath: '.', entries: [] })
  show(true)
  await click('Laptop · ./repo')
  if (!clear) await click('..')
  if (clear) await click('Unbind')
  const value = clear ? { clearWorkspace: true, resume: false } : { workspaceId: machine.id, workingDirectory: '.', resume: false }
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0]).toMatchObject({ expectedTurnClock: 4n })
  expect(rpc.submitControl.mock.calls[0][0].action).toStrictEqual({ case: 'config', value })
})

it('allows offline drafts, keeps the selection on cancel and clears it without a config', async () => {
  const offline = { ...machine, environment: { availability: 2, files: true } }
  rpc.listWorkspaces.mockResolvedValue({ items: [offline] })
  rpc.getWorkspace.mockResolvedValue({ workspace: offline })
  show()
  await click('Workspace')
  await click('Laptop')
  await vi.waitFor(() => expect(button('Laptop · .')).toBeTruthy())
  await click('Laptop · .')
  await closeMenu()
  await click('Laptop · .')
  await click('Unbind')
  await vi.waitFor(() => expect(button('Workspace')).toBeTruthy())
  expect(rpc.browseDirectory).not.toHaveBeenCalled()
  expect(rpc.submitControl).not.toHaveBeenCalled()
})

it('keeps the saved binding and reports a rejected config without replaying it', async () => {
  const rejected = { code: 'workspace.access_revoked', status: 403 }
  rpc.submitControl.mockRejectedValueOnce(rejected)
  show(true)
  await click('Laptop · ./repo')
  await click('Unbind')
  await vi.waitFor(() => expect(toastApiError).toHaveBeenCalledWith(rejected, expect.any(String)))
  await vi.waitFor(() => expect(button('Laptop · ./repo')?.disabled).toBe(false))
  expect(rpc.submitControl).toHaveBeenCalledOnce()
})

async function bindDraft() {
  show()
  await selectWorkspace()
}

async function selectWorkspace() {
  await click('Workspace')
  await click('Laptop')
  await vi.waitFor(() => expect(button('Laptop · .')).toBeTruthy())
  await click('Laptop · .')
  await click('repo')
  await vi.waitFor(() => expect(button('Laptop · ./repo')).toBeTruthy())
}

function WelcomeComposer() {
  const turn = useChatTurn(session, drafts, () => {})
  return <ConversationComposer session={session} turn={turn} welcome messages={[]} onNewSession={() => {}} />
}

function WorkspaceSettings() {
  const identity = { ...session, teamSlot: session.tenantId, authVersion: getAuthRequestVersion() }
  const disable = useDisableWorkspaceMutation(identity)
  const enable = useEnableWorkspaceMutation(identity)
  const remove = useDeleteWorkspaceMutation(identity)
  return <>
    <button onClick={() => disable.mutate(machine.id)}>Disable</button>
    <button onClick={() => enable.mutate(machine.id)}>Enable</button>
    <button onClick={() => remove.mutate(machine.id)}>Delete</button>
    {(disable.isError || remove.isError) && <span>Action failed</span>}
  </>
}

async function mountWithSettings() {
  root.render(<QueryClientProvider client={appQueryClient}><WelcomeComposer /><WorkspaceSettings /></QueryClientProvider>)
  await selectWorkspace()
  const send = document.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!
  await vi.waitFor(() => expect(send.disabled).toBe(false))
  return send
}

it.each(['Disable', 'Delete'])('blocks the mounted composer when settings apply %s', async action => {
  const send = await mountWithSettings()
  await click(action)
  await vi.waitFor(() => expect(document.querySelector('[role=alert]')?.textContent).toContain('Workspace unavailable'))
  expect(send.disabled).toBe(true)
  send.click()
  expect(rpc.submitControl).not.toHaveBeenCalled()
  if (action === 'Delete') return

  const check = Promise.withResolvers<unknown>()
  rpc.getWorkspace.mockReturnValueOnce(check.promise)
  await click('Enable')
  await vi.waitFor(() => expect(rpc.getWorkspace).toHaveBeenCalledTimes(2))
  expect(send.disabled).toBe(true)
  check.resolve({ workspace: machine })
  await vi.waitFor(() => expect(send.disabled).toBe(false))
  expect(document.querySelector('[role=alert]')).toBeNull()
  send.click()
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0].action.value).toMatchObject(binding)
})

it.each(['Disable', 'Delete'])('keeps the binding available when settings fail to %s', async action => {
  const send = await mountWithSettings()
  const request = action === 'Disable' ? rpc.disableWorkspace : rpc.deleteWorkspace
  request.mockRejectedValueOnce(new Error('Request failed'))
  await click(action)
  await vi.waitFor(() => expect(document.body.textContent).toContain('Action failed'))
  expect(document.querySelector('[role=alert]')).toBeNull()
  expect(send.disabled).toBe(false)
  send.click()
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
})

it('ignores a successful settings response after the account changes', async () => {
  await mountWithSettings()
  const request = Promise.withResolvers<unknown>()
  rpc.deleteWorkspace.mockReturnValueOnce(request.promise)
  await click('Delete')
  await vi.waitFor(() => expect(rpc.deleteWorkspace).toHaveBeenCalledOnce())
  appQueryClient.setQueryData(CURRENT_USER_QUERY_KEY, { id: 'another' })
  request.resolve({})
  await vi.waitFor(() => expect(appQueryClient.isMutating()).toBe(0))
  const scope = ['v2', session.tenantId, 'chatWorkspaces', session.userId]
  expect(appQueryClient.getQueryData([...scope, 'bound', machine.id])).toEqual(machine)
  expect(appQueryClient.getQueryData([...scope, 'listRevoked', machine.id])).not.toBe(true)
})

it.each([
  { scenario: 'team round trip and enable', switchTeams: true, enable: true },
  { scenario: 'settings remount and enable', switchTeams: false, enable: true },
  { scenario: 'team round trip without another request', switchTeams: true, enable: false },
])(
  'ignores a late disable after a $scenario', async ({ switchTeams, enable }) => {
    const send = await mountWithSettings()
    const disable = Promise.withResolvers<unknown>()
    rpc.disableWorkspace.mockReturnValueOnce(disable.promise)
    await click('Disable')
    await vi.waitFor(() => expect(rpc.disableWorkspace).toHaveBeenCalledOnce())

    if (!switchTeams) {
      const previous = button('Enable')
      root.render(
        <QueryClientProvider client={appQueryClient}><WelcomeComposer /><WorkspaceSettings key="new" /></QueryClientProvider>,
      )
      await vi.waitFor(() => expect(button('Enable')).not.toBe(previous))
    } else {
      setCurrentTeamId('other')
      setCurrentTeamId(session.tenantId)
      // Team changes drop the first draft binding. Confirm it again in the new session.
      await selectWorkspace()
      await vi.waitFor(() => expect(send.disabled).toBe(false))
    }
    if (enable) {
      const reads = rpc.getWorkspace.mock.calls.length
      await click('Enable')
      await vi.waitFor(() => expect(rpc.getWorkspace).toHaveBeenCalledTimes(reads + 1))
      await vi.waitFor(() => expect(appQueryClient.isMutating()).toBe(1))
    }
    const scope = ['v2', session.tenantId, 'chatWorkspaces', session.userId]
    await vi.waitFor(() => expect(appQueryClient.getQueryState([...scope, 'bound', machine.id])?.fetchStatus).toBe('idle'))
    const list = workspaceKeys.list(session.tenantId, session.userId)
    appQueryClient.setQueryData(list, { items: [machine] })
    disable.resolve({ workspace: { ...machine, lifecycle: 2 } })
    await vi.waitFor(() => expect(appQueryClient.isMutating()).toBe(0))
    expect(appQueryClient.getQueryData([...scope, 'bound', machine.id])).toEqual(machine)
    expect(appQueryClient.getQueryData([...scope, 'listRevoked', machine.id])).not.toBe(true)
    expect(appQueryClient.getQueryState(list)?.isInvalidated).toBe(false)
    expect(document.querySelector('[role=alert]')).toBeNull()
    expect(send.disabled).toBe(false)
    send.click()
    await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
    expect(rpc.submitControl.mock.calls[0][0].action.value).toMatchObject(binding)
  },
)

it('keeps a workspace-only draft through a Switch drafts round trip and submits its original directory', async () => {
  updateDraft(draftKey, { saved: [{ text: 'draft B', files: [] }] })
  root.render(<QueryClientProvider client={appQueryClient}><WelcomeComposer /></QueryClientProvider>)
  await selectWorkspace()
  const editor = document.querySelector('textarea')!
  expect(editor.value).toBe('hello')
  fill(editor, '')
  await vi.waitFor(() => expect(button('Workspace')).toBeTruthy())
  await selectWorkspace()
  const original = getDraftParts(draftKey).workspace
  expect(original?.binding).toEqual(binding)
  await click('Switch drafts')
  await vi.waitFor(() => expect(editor.value).toBe('draft B'))
  expect(getDraftParts(draftKey).workspace).toBeUndefined()
  await click('Switch drafts')
  await vi.waitFor(() => expect(editor.value).toBe(''))
  expect(getDraftParts(draftKey).workspace).toBe(original)
  expect(button('Laptop · ./repo')).toBeTruthy()
  fill(editor, 'new input')
  const send = document.querySelector<HTMLButtonElement>('button[aria-label="Send"]')!
  await vi.waitFor(() => expect(send.disabled).toBe(false))
  send.click()
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0].action.value).toMatchObject({ text: 'new input', ...binding })
})

it('drops saved workspace bindings on team switch without losing text or leaving empty slots', async () => {
  updateDraft(draftKey, { saved: [
    { text: '', files: [], workspace: { binding } },
    { text: 'keep', files: [], workspace: { binding } },
  ] })
  await runTeamSwitchHooks(session.tenantId, 'other')
  expect(getDraftParts(draftKey).saved).toEqual([{ text: 'keep', files: [] }])
})

it('keeps a binding with its draft across shell remounts but not on a different draft or after send', async () => {
  await bindDraft()
  remount()
  await vi.waitFor(() => expect(button('Laptop · ./repo')).toBeTruthy())
  show(false, 'another')
  await vi.waitFor(() => expect(button('Workspace')).toBeTruthy())
  show()
  await vi.waitFor(() => expect(button('Laptop · ./repo')).toBeTruthy())
  await click('Send')
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledOnce())
  expect(rpc.submitControl.mock.calls[0][0].action.value).toMatchObject({ text: 'hello', ...binding })
  expect(getDraftParts(draftKey).workspace).toBeUndefined()
})

it.each(['clear', 'switch team'])('forgets the confirmed draft binding on %s', async action => {
  await bindDraft()
  if (action === 'clear') await click('Clear')
  else await runTeamSwitchHooks(session.tenantId, 'other')
  await vi.waitFor(() => expect(button('Workspace')).toBeTruthy())
  expect(getDraftParts(draftKey).workspace).toBeUndefined()
})

it.each(['disabled', 'removed'])('blocks a %s binding even after cancelling the refreshed list', async status => {
  await bindDraft()
  rpc.listWorkspaces.mockResolvedValue({ items: status === 'disabled' ? [{ ...machine, lifecycle: 2 }] : [] })
  await click('Laptop · ./repo')
  await vi.waitFor(() => expect(getDraftParts(draftKey).workspace?.invalid).toBe(true))
  await closeMenu()
  remount()
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(true))
  button('Send')!.click()
  expect(rpc.submitControl).not.toHaveBeenCalled()
  await click('Laptop · ./repo')
  await click('Unbind')
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(false))
})

it('blocks a missing workspace reported by the detail endpoint', async () => {
  await bindDraft()
  rpc.getWorkspace.mockRejectedValue({ code: 'workspace.not_found', status: 404 })
  void appQueryClient.invalidateQueries({ queryKey: ['v2', session.tenantId, 'chatWorkspaces', session.userId, 'bound', machine.id] })
  await vi.waitFor(() => expect(getDraftParts(draftKey).workspace?.invalid).toBe(true))
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(true))
  await click('Laptop · ./repo')
  await vi.waitFor(() => expect(enabled(menuItem('Laptop'))).toBe(false))
  expect(rpc.submitControl).not.toHaveBeenCalled()
})

it('does not confuse an off-page workspace with a missing registration', async () => {
  await bindDraft()
  rpc.listWorkspaces.mockResolvedValue({ items: [], nextPageToken: 'next' })
  await click('Laptop · ./repo')
  await vi.waitFor(() => expect(rpc.listWorkspaces).toHaveBeenCalledTimes(3))
  await vi.waitFor(() => expect(menuItem('repo')).toBeTruthy())
  await closeMenu()
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(false))
  expect(getDraftParts(draftKey).workspace?.binding).toEqual(binding)
})

it('locks an already open picker and its Unbind action when tools become pending', async () => {
  show(true)
  await click('Laptop · ./repo')
  await vi.waitFor(() => expect(enabled(menuItem('Unbind'))).toBe(true))
  const key = ['v2', session.tenantId, 'chat', session.userId, session.conversationId]
  appQueryClient.setQueryData(key, (data: object) => ({ ...data, stage: 'await_pending' }))
  await vi.waitFor(() => expect(enabled(menuItem('Unbind'))).toBe(false))
  expect(enabled(menuItem('Laptop'))).toBe(false)
  menuItem('Unbind')!.click()
  expect(rpc.submitControl).not.toHaveBeenCalled()
})

it.each([{ stage: 'await_pending' }, { pendingTools: [{ id: 'tool' }] }, { pending: [{ messageId: 'queued', text: 'next' }] }])(
  'locks switching and unbinding with a closed turn and pending work: %o', async state => {
    const page = await rpc.getConversation()
    rpc.getConversation.mockResolvedValue({ ...page, state: { ...page.state, ...state } })
    show(true)
    await vi.waitFor(() => expect(button('Laptop · ./repo')?.disabled).toBe(true))
    button('Laptop · ./repo')!.click()
    expect(button('Unbind')).toBeUndefined()
    expect(rpc.submitControl).not.toHaveBeenCalled()
  },
)

function fill(input: HTMLInputElement | HTMLTextAreaElement, value: string) {
  Object.getOwnPropertyDescriptor(Object.getPrototypeOf(input), 'value')!.set!.call(input, value)
  input.dispatchEvent(new Event('input', { bubbles: true }))
}

it('applies a manually entered directory and rejects an invalid one', async () => {
  await bindDraft()
  await click('Laptop · ./repo')
  await vi.waitFor(() => expect(menuItem('repo')).toBeTruthy())
  const path = document.querySelector<HTMLInputElement>('input[dir=ltr][aria-label="Working directory"]')!
  fill(path, 'dir\0x')
  path.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
  expect(getDraftParts(draftKey).workspace?.binding).toEqual(binding)
  fill(path, '/srv/app')
  path.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
  await vi.waitFor(() => expect(button('Laptop · /srv/app')).toBeTruthy())
  expect(getDraftParts(draftKey).workspace?.binding).toEqual({ workspaceId: machine.id, workingDirectory: '/srv/app' })
})

it('shows and dismisses a failed config receipt after remount without replaying the command', async () => {
  show(true)
  await click('Laptop · ./repo')
  await click('Unbind')
  await vi.waitFor(() => expect(rpc.watchTurn).toHaveBeenCalledOnce())
  const { messageId } = rpc.submitControl.mock.calls[0][0]
  expect(safeSessionGet(controlKey)).toBe(messageId)
  rpc.watchTurn.mockImplementation(() => { throw { code: 'workspace.disabled', status: 403, metadata: { settled_message_id: messageId } } })
  remount(true)
  await vi.waitFor(() => expect(document.querySelector('[role=alert]')?.textContent).toContain('Couldn’t apply settings'))
  expect(safeSessionGet(controlKey)).toBeNull()
  expect(rpc.submitControl).toHaveBeenCalledOnce()
  expect(rpc.watchTurn).toHaveBeenLastCalledWith(expect.objectContaining({ messageId }), expect.anything())
  await click('Close')
  await vi.waitFor(() => expect(document.querySelector('[role=alert]')).toBeNull())
})

it('recovers only the rejected input’s workspace and never overwrites a workspace-only draft', async () => {
  const nextId = 'welcome'
  const nextKey = JSON.stringify([session.tenantId, session.userId, nextId])
  const other = { binding: { workspaceId: 'another', workingDirectory: '/work/B' } }
  await bindDraft()
  rpc.submitControl.mockRejectedValueOnce({ code: 'workspace.access_revoked', status: 403 })
  await click('Send')
  await vi.waitFor(() => expect(drafts.get(session.conversationId)?.unconfirmed[0]?.error).toBeTruthy())
  const failed = drafts.get(session.conversationId)!.unconfirmed[0]
  expect(failed.workspace).toEqual(binding)
  expect(getDraftParts(draftKey).workspace).toBeUndefined()
  const recover = () => missingDraftRecovery(drafts, session, nextId, '', failed)
  const stale = recover()
  expect(stale).toBeDefined()
  try {
    updateDraft(nextKey, { workspace: other })
    expect(recover()).toBeUndefined()
    stale!()
    expect(getDraftParts(nextKey).workspace).toBe(other)
    expect(drafts.has(nextId)).toBe(false)
    expect(drafts.get(session.conversationId)?.unconfirmed[0]).toBe(failed)
    updateDraft(nextKey, { workspace: undefined })
    recover()!()
    expect(drafts.get(nextId)?.draft).toBe('hello')
    expect(getDraftParts(nextKey).workspace?.binding).toEqual(binding)
    expect(drafts.has(session.conversationId)).toBe(false)
  } finally {
    updateDraft(nextKey, { workspace: undefined })
  }
})

it.each(['revoked', 'changed', 'checking'])('preserves input and files if the draft target is %s during upload', async change => {
  await bindDraft()
  const file = new File(['test'], 'note.txt', { type: 'text/plain' })
  updateDraft(draftKey, { files: [{ id: 'file', file }] })
  const upload = Promise.withResolvers<unknown>()
  rpc.uploadAttachment.mockReturnValueOnce(upload.promise)
  await vi.waitFor(() => expect(getDraftParts(draftKey).files).toHaveLength(1))
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(false))
  await click('Send')
  await vi.waitFor(() => expect(rpc.uploadAttachment).toHaveBeenCalledOnce())
  const queryKey = ['v2', session.tenantId, 'chatWorkspaces', session.userId, 'bound', machine.id]
  if (change === 'revoked') appQueryClient.setQueryData(queryKey, { ...machine, lifecycle: 2 })
  if (change === 'changed') updateDraft(draftKey, { workspace: { binding: { ...binding, workingDirectory: '/other' } } })
  if (change === 'checking') {
    rpc.getWorkspace.mockReturnValueOnce(new Promise(() => {}))
    void appQueryClient.invalidateQueries({ queryKey })
  }
  upload.resolve({ attachment: { name: file.name, storageKey: 'key' } })
  await vi.waitFor(() => expect(document.body.textContent).toContain('Upload conflict'))
  if (change === 'revoked') expect(document.querySelector('[role=alert]')?.textContent).toContain('Workspace unavailable')
  expect(rpc.submitControl).not.toHaveBeenCalled()
  expect(drafts.get(session.conversationId)).toEqual({ draft: 'hello', unconfirmed: [] })
  expect(getDraftParts(draftKey).files[0].file).toBe(file)
})

it.each(['detail', 'list', 'missing'])('blocks a saved binding revoked by %s until a successful config', async source => {
  const disabled = { ...machine, lifecycle: 2 }
  const other = { ...machine, id: 'other', name: 'Desktop' }
  rpc.getWorkspace.mockImplementation(({ workspaceId }) => Promise.resolve({
    workspace: workspaceId === other.id ? other : source === 'detail' ? disabled : source === 'missing' ? undefined : machine,
  }))
  rpc.listWorkspaces.mockResolvedValue({ items: [source === 'list' ? disabled : machine, other] })
  show(true)
  await vi.waitFor(() => expect(button(source === 'missing' ? 'machine · ./repo' : 'Laptop · ./repo')?.disabled).toBe(false))
  if (source === 'list') {
    await click('Laptop · ./repo')
    await vi.waitFor(() => expect(enabled(menuItem('Laptop'))).toBe(false))
    await closeMenu()
  }
  await vi.waitFor(() => expect(document.querySelector('[role=alert]')?.textContent).toContain('Workspace unavailable'))
  expect(button('Send')?.disabled).toBe(true)
  button('Send')!.click()
  expect(rpc.submitControl).not.toHaveBeenCalled()
  await click(source === 'missing' ? 'machine · ./repo' : 'Laptop · ./repo')
  await vi.waitFor(() => expect(menuItem('Desktop')).toBeTruthy())
  const switchMachine = source === 'list'
  const page = await rpc.getConversation()
  const settings = switchMachine ? { ...model, workspaceId: other.id, workingDirectory: '.' } : model
  rpc.getConversation.mockResolvedValue({ ...page, state: { ...page.state, turnClock: 5n, headCommitIndex: 3n, settings } })
  rpc.watchTurn.mockReturnValueOnce({ async *[Symbol.asyncIterator]() { yield { event: { case: 'controlApplied' } } } })
  await click(switchMachine ? 'Desktop' : 'Unbind')
  await vi.waitFor(() => expect(button(switchMachine ? 'Desktop · .' : 'Workspace')?.disabled).toBe(false))
  await vi.waitFor(() => expect(button('Send')?.disabled).toBe(false))
  expect(document.querySelector('[role=alert]')).toBeNull()
  await click('Send')
  await vi.waitFor(() => expect(rpc.submitControl).toHaveBeenCalledTimes(2))
  expect(rpc.submitControl.mock.calls[1][0].action).toEqual({ case: 'input', value: { text: 'hello', attachments: [] } })
})
