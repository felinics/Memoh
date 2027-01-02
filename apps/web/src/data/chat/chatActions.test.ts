import { create } from '@bufbuild/protobuf'
import { AgentChatService, AgentObservationService, ChatAttachmentSchema, ConversationStateSchema } from '@memoh/api-sdk'
import { afterEach, expect, it, vi } from 'vitest'
import { observationClient } from '../v2'
import { activeMessage, type ConversationView } from './chatHistory'
import { canAppendToTurn, preview, sameUploadTarget, savedRows, subscription, transcript } from './chatTurn'
import { fetchSessions } from './sessions.queries'

const conversation = AgentChatService.method.getConversation.output
const target = { providerId: 'provider', model: 'model' }

afterEach(() => vi.restoreAllMocks())

it('does not select a queued follow-up as the stop/watch target of an ownerless turn', () => {
  const head: ConversationView = {
    ...create(conversation),
    ...create(ConversationStateSchema, { turnOpen: true, pending: [{ messageId: 'queued' }] }),
    ...target,
  }
  expect(activeMessage(head)).toBe('')
  const system = { ...head, turnClock: 7n, canAppend: true, phase: 'running' }
  expect(activeMessage(system)).toBe('')
  expect(canAppendToTurn(system)).toBe(true)
  expect(canAppendToTurn({ ...system, canAppend: false })).toBe(false)
  expect(canAppendToTurn({ ...system, turnClock: 0n })).toBe(false)
  expect(activeMessage({ ...head, activeMessageId: 'owner' })).toBe('owner')
})

it('compares the upload target by revision and turn even when Observe republishes the head', () => {
  const head: ConversationView = {
    ...create(conversation),
    ...create(ConversationStateSchema, { turnClock: 7n, revertClock: 2n, headCommitIndex: 19n,
      turnOpen: true, canAppend: true, activeMessageId: 'owner' }),
    ...target,
  }
  expect(sameUploadTarget(head, { ...head, title: 'New title' })).toBe(true)
  expect(sameUploadTarget(head, { ...head, headCommitIndex: 20n })).toBe(true)
  for (const changed of [{ revertClock: 3n }, { turnClock: 8n }, { canAppend: false }, { turnOpen: false },
    { workspaceId: 'another' }, { workingDirectory: '/elsewhere' },
    { activeMessageId: 'other' }, { phase: 'cancelling' }, { model: 'different' }, { headCommitIndex: 18n }]) {
    expect(sameUploadTarget(head, { ...head, ...changed })).toBe(false)
  }
  expect(sameUploadTarget(head, null)).toBe(false)
})

it('echoes an attachment-only draft, then replaces it with exactly one committed history anchor', () => {
  const file = create(ChatAttachmentSchema, { name: 'demo.txt', kind: 'file', storageKey: 'storage-key' })
  const live = preview(subscription('owner', target, '', [file]), 'submitting')
  const draft = transcript([], null, live)
  expect(draft).toHaveLength(1)
  expect(draft[0].commitIndex).toBeUndefined()
  expect(draft[0].content.value).toMatchObject({ text: '', attachments: [file] })
  const page = create(conversation, { items: [
    { pos: { commitIndex: 15n, partIndex: 4 }, content: { case: 'user', value: live.user! } },
  ] })
  const persisted = transcript(savedRows(page.items), null, live)
  expect(persisted).toHaveLength(1)
  expect(persisted[0]).toMatchObject({ key: '15:4', commitIndex: 15n, content: { value: { attachments: [file] } } })
})

it('reads the archived directory with the captured tenant, explicit titles and deletion guards', async () => {
  const list = vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
    create(AgentObservationService.method.listConversations.output, {
      items: [
        { conversationId: 'a', title: 'Renamed', preview: 'Old', archivedAt: { seconds: 1n }, activeChildCount: 1 },
        { conversationId: 'b', preview: 'New', waiting: true, hasPendingAsk: true },
      ], nextPageToken: 'next',
    }),
  )
  const result = await fetchSessions({ includeArchived: true, cursor: 'previous' }, undefined, 'team')
  expect(list).toHaveBeenCalledWith(expect.objectContaining({ includeArchived: true, pageToken: 'previous' }),
    expect.objectContaining({ headers: { 'X-Memoh-Tenant-ID': 'team' } }))
  expect(result.next_cursor).toBe('next')
  expect(result.items).toMatchObject([
    { id: 'a', title: 'Renamed', archived: true, deletionBlocked: true },
    { id: 'b', title: 'New', archived: false, deletionBlocked: true, attention_kind: 'needs_input' },
  ])
})
