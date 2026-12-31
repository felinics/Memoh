import { ChatOutcome, type ChatTool } from '@memoh/api-sdk'
import type { ToolCallBlock, ChatMessage, ChatAssistantTurn } from '@memohai/core/chat-engine'

import { timestampDate } from '@bufbuild/protobuf/wkt'
import { useQueries, useQuery } from '@tanstack/react-query'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { getCurrentTeamId, observationClient } from '../v2'
import { useMessages, type Messages } from '@/infra/i18n'
import { chatClient, earlier, readForTenant, type ChatSession } from './chatHistory'
import { savedRows, type ChatRow, type HistoryTarget, type useChatTurn } from './chatTurn'

// Failure notices arrive as display text, without the structured error code.
function failureMessage(notice: string, m: Messages) {
  switch (notice) {
    case 'The response stopped because it reached the model\'s output token limit.':
      return m.errors_output_truncated()
    case 'The response was stopped by the provider\'s content filter.':
      return m.errors_external_runtime_request_blocked()
    case 'The provider did not complete the response.':
      return m.errors_agent_response_interrupted()
    default:
      return m.chat_sendFailed()
  }
}

function parseToolValue(value: string): unknown {
  if (!value) return null
  try {
    return JSON.parse(value)
  } catch {
    return value
  }
}

export function chatToolBlock(tool: ChatTool, id: number) {
  const result = parseToolValue(tool.resultJson)
  const block: ToolCallBlock & { isError: boolean } = {
    type: 'tool', id, name: tool.name, toolName: tool.name,
    tool_call_id: tool.instanceId, toolCallId: tool.instanceId,
    input: parseToolValue(tool.argumentsJson), result, output: result,
    running: !tool.resultJson, done: !!tool.resultJson, isError: tool.isError,
  }
  return { block }
}

export function useChatImage(teamId: string, storageKey: string) {
  const scope = currentWorkspaceSessionKey()
  return useQuery({
    queryKey: ['v2', teamId, 'chatImage', scope, storageKey],
    staleTime: Infinity, gcTime: 60_000, retry: false,
    enabled: !!scope && teamId === getCurrentTeamId(),
    queryFn: async ({ signal }) => {
      const { data, mimeType } = await chatClient.getAttachment({ storageKey }, {
        signal, headers: { 'X-Memoh-Tenant-ID': teamId },
      })
      if (scope !== currentWorkspaceSessionKey() || !/^image\/(png|jpeg|gif|webp)$/i.test(mimeType)) {
        throw new Error('Invalid attachment')
      }
      return new Promise<string>((resolve, reject) => {
        const reader = new FileReader()
        reader.onload = () => resolve(String(reader.result))
        reader.onerror = () => reject(reader.error)
        reader.readAsDataURL(new Blob([new Uint8Array(data)], { type: mimeType }))
      })
    },
  })
}

export function useConversationTranscript(session: ChatSession, turn: ReturnType<typeof useChatTurn>) {
  const m = useMessages()
  const revision = turn.history.data?.revertClock
  const saved = turn.history.data?.items
  const firstCommit = saved?.[0]?.pos?.commitIndex
  const lastCommit = saved?.at(-1)?.pos?.commitIndex
  const metadata = useQuery({
    queryKey: ['v2', session.tenantId, 'chatRecords', session.userId, session.conversationId,
      revision?.toString(), firstCommit?.toString(), lastCommit?.toString()],
    enabled: firstCommit !== undefined && lastCommit !== undefined,
    staleTime: Infinity,
    queryFn: async ({ signal }) => {
      const records = new Map<string, { timestamp: string; thoughts: number }>()
      if (!firstCommit || !lastCommit) return records
      let range = {
        conversationId: session.conversationId, expectedRevertClock: revision,
        afterCommitIndex: firstCommit - 1n, upToCommitIndex: lastCommit,
      }
      let thoughts = 0
      for (;;) {
        const page = await readForTenant(session, signal, options =>
          observationClient.getConversationHistory({ range }, options))
        for (const record of page.items) {
          // Private reasoning exposes its position, never its text or duration.
          if (record.commitType === 'Work.Reasoning') thoughts++
          if (!record.pos || (!record.message && record.commitType !== 'Work.CompletedTool')) continue
          const timestamp = record.createdAt ? timestampDate(record.createdAt).toISOString() : ''
          records.set(`${record.pos.commitIndex}:${record.pos.partIndex}`, { timestamp, thoughts })
          thoughts = 0
        }
        if (!page.next) return records
        if (page.next.afterCommitIndex <= range.afterCommitIndex) throw new Error('Invalid history cursor')
        range = { ...range, afterCommitIndex: page.next.afterCommitIndex }
      }
    },
  })
  const groups = turn.items.flatMap(({ content }) => content.case === 'work' ? [content.value] : [])
  const work = useQueries({
    queries: groups.map(group => ({
      queryKey: [
        'v2', session.tenantId, 'chatWork', session.userId, session.conversationId, revision?.toString(),
        group.first?.commitIndex.toString(), group.first?.partIndex, group.last?.commitIndex.toString(), group.last?.partIndex,
      ],
      staleTime: Infinity,
      queryFn: async ({ signal }: { signal: AbortSignal }) => {
        const result: ChatRow[] = []
        let first = group.first
        const last = group.last
        while (first && last) {
          const range = { first, last, conversationId: session.conversationId, expectedRevertClock: revision }
          const page = await readForTenant(session, signal, options => chatClient.getChatWork(range, options))
          result.push(...savedRows(page.items))
          if (page.nextFirst && !earlier(first, page.nextFirst)) throw new Error('Invalid work cursor')
          first = page.nextFirst
        }
        return result
      },
    })),
  })
  let groupIndex = 0
  const rows = turn.items.flatMap(row => {
    if (row.content.case !== 'work') return [row]
    const query = work[groupIndex++]
    return query.data ?? [row]
  })
  const messages: ChatMessage[] = []
  const historyTargets = new Map<string, HistoryTarget>()
  let assistant: ChatAssistantTurn | undefined
  let turnId = ''
  for (const { content, key, hasNotice, commitIndex } of rows) {
    const record = metadata.data?.get(key)
    if (content.case === 'answeredAsk') {
      const { form, answers, messageId } = content.value
      const text = form?.questions.map(question => {
        const answer = answers[question.id]
        const value = !answer ? m.chat_answers_unanswered() : answer.skipped ? m.chat_answers_skipped()
          : question.isSecret ? m.chat_ask_hidden() : [...answer.answers, answer.userNote].filter(Boolean).join(', ')
        return `${question.question}\n${value}`
      }).join('\n\n')
      turnId = messageId || key
      assistant = undefined
      if (text) messages.push({ id: `answer:${key}`, role: 'user', turnId, text, attachments: [],
        timestamp: record?.timestamp ?? '', isSelf: true, streaming: false })
      continue
    }
    if (content.case === 'user') {
      turnId = content.value.messageId
      assistant = undefined
      const id = `user:${turnId}`
      if (commitIndex && revision !== undefined) historyTargets.set(id, { targetCommitIndex: commitIndex, expectedRevertClock: revision })
      messages.push({
        id, role: 'user', turnId, text: content.value.text,
        attachments: content.value.attachments.map(file => ({
          type: file.kind, name: file.name, mime: file.mimeType, size: Number(file.sizeBytes), storage_key: file.storageKey,
          url: /^data:image\/(png|jpeg|gif|webp);base64,/i.test(file.url) ? file.url : undefined,
        })),
        timestamp: record?.timestamp ?? '', isSelf: true, streaming: false,
      })
      continue
    }
    if (!assistant) {
      assistant = { id: `reply:${turnId || key}`, role: 'assistant', turnId, timestamp: '', messages: [], streaming: false }
      messages.push(assistant)
    }
    // One bubble may combine several committed rows. Only a persisted text position
    // can anchor a history action, never a preview offset or a turn UUID.
    if (commitIndex && revision !== undefined && (content.case === 'commentary' || content.case === 'finalText')) {
      historyTargets.set(assistant.id, { targetCommitIndex: commitIndex, expectedRevertClock: revision })
    }
    const blocks = assistant.messages
    if (record?.timestamp && (content.case === 'finalText' || !assistant.timestamp)) assistant.timestamp = record.timestamp
    const id = blocks.length
    switch (content.case) {
      case 'reasoning':
      case 'reasoningText':
        blocks.push({ id, type: 'reasoning', content: content.value })
        break
      case 'preview':
      case 'commentary':
      case 'finalText':
        blocks.push({ id, type: 'text', content: content.value })
        break
      case 'progress':
        blocks.push({ id, type: 'notice', content: content.value })
        break
      case 'tool':
        blocks.push(chatToolBlock(content.value, id).block)
        break
      case 'failureNotice':
        blocks.push({ id, type: 'error', content: failureMessage(content.value, m) })
        break
      case 'outcome':
        if (content.value === ChatOutcome.CANCELLED) blocks.push({ id, type: 'notice', content: m.chat_answers_cancelled() })
        else if (!hasNotice && content.value !== ChatOutcome.SUCCESS && content.value !== ChatOutcome.UNSPECIFIED) {
          blocks.push({ id, type: 'error', content: content.value === ChatOutcome.INTERRUPTED ? m.errors_agent_response_interrupted() : m.chat_sendFailed() })
        }
        assistant.settled = true
        break
    }
  }
  if (turn.live && !turn.live.configuring && (turnId === turn.live.messageId ||
    (turn.history.data?.activeMessageId === turn.live.messageId && !turn.history.data.pending.some(user => user.messageId === turnId)))) {
    if (!assistant) {
      assistant = { id: `reply:${turnId}`, role: 'assistant', turnId, timestamp: '', messages: [], streaming: true, __optimistic: true }
      messages.push(assistant)
    }
    assistant.streaming = !assistant.settled
  }
  return {
    messages, historyTargets, history: turn.history, loadingOlder: turn.older.isFetching, onOlder: turn.onOlder,
    loadOlderFailed: turn.older.isError,
    loadingWork: metadata.isLoading || work.some(query => query.isLoading),
    workError: work.find(query => query.isError) ?? (metadata.isError ? metadata : undefined),
  }
}
