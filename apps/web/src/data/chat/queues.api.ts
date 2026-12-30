import {
  deleteBotsByBotIdSessionsBySessionIdFollowUpQueueByItemId,
  deleteBotsByBotIdSessionsBySessionIdSteerQueueByItemId,
  getBotsByBotIdSessionsBySessionIdQueue,
  patchBotsByBotIdSessionsBySessionIdFollowUpQueueByItemId,
  patchBotsByBotIdSessionsBySessionIdSteerQueueByItemId,
  postBotsByBotIdSessionsBySessionIdFollowUpQueue,
  postBotsByBotIdSessionsBySessionIdFollowUpQueueByItemIdSteer,
  postBotsByBotIdSessionsBySessionIdSteerQueue,
  putBotsByBotIdSessionsBySessionIdFollowUpQueueReorder,
  putBotsByBotIdSessionsBySessionIdSteerQueueReorder,
  type HandlersFollowUpQueueItemResponse,
  type HandlersSteerQueueItemResponse,
} from '@memohai/sdk'
import { getMessages } from '@/infra/i18n'
import { dataPlaneTeamHeaders } from '../transport/client'
import { UserFacingError } from '../transport/errors'

export interface SessionQueueItem {
  item_id: string
  text?: string
  content?: string
  status?: string
  position?: number
  created_at?: string
  [key: string]: unknown
}

export interface SessionQueuesResponse {
  steer?: SessionQueueItem[]
  follow_up?: SessionQueueItem[]
  steer_supported?: boolean
}

export class ClosedQueueItemError extends UserFacingError {}

type QueueReceipt = HandlersSteerQueueItemResponse | HandlersFollowUpQueueItemResponse

function toQueueItem(item: QueueReceipt | undefined): SessionQueueItem {
  const id = item?.item_id?.trim()
  if (!id) throw new UserFacingError(getMessages().chat_queue_unconfirmed())
  return { ...item, item_id: id }
}

const toQueueItems = (items: QueueReceipt[] | undefined): SessionQueueItem[] =>
  (items ?? []).filter((item) => Boolean(item?.item_id?.trim())).map(toQueueItem)

function admittedItem(item: QueueReceipt | undefined): SessionQueueItem {
  const receipt = toQueueItem(item)
  if (receipt.status === 'expired' || receipt.status === 'canceled' || receipt.status === 'rejected') {
    throw new ClosedQueueItemError(getMessages().chat_queue_notAccepted())
  }
  return receipt
}

const queuePath = (botId: string, sessionId: string) => ({ bot_id: botId.trim(), session_id: sessionId.trim() })
const itemPath = (botId: string, sessionId: string, itemId: string) => ({ ...queuePath(botId, sessionId), item_id: itemId.trim() })

export async function fetchSessionQueues(botId: string, sessionId: string, teamId?: string): Promise<SessionQueuesResponse> {
  const { data } = await getBotsByBotIdSessionsBySessionIdQueue({
    path: queuePath(botId, sessionId), headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return { steer: toQueueItems(data?.steer), follow_up: toQueueItems(data?.follow_up), steer_supported: data?.steer_supported === true }
}

export async function enqueueFollowUpQueue(botId: string, sessionId: string, text: string, invocationId: string, teamId?: string): Promise<SessionQueueItem> {
  const { data } = await postBotsByBotIdSessionsBySessionIdFollowUpQueue({
    path: queuePath(botId, sessionId), signal: AbortSignal.timeout(15_000), body: { invocation_id: invocationId, text }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return admittedItem(data)
}

export async function enqueueSteerQueue(botId: string, sessionId: string, text: string, invocationId: string, teamId?: string): Promise<SessionQueueItem> {
  const { data } = await postBotsByBotIdSessionsBySessionIdSteerQueue({
    path: queuePath(botId, sessionId), signal: AbortSignal.timeout(15_000), body: { invocation_id: invocationId, text }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return admittedItem(data)
}

export async function updateFollowUpQueueItem(botId: string, sessionId: string, itemId: string, text: string, teamId?: string): Promise<SessionQueueItem> {
  const { data } = await patchBotsByBotIdSessionsBySessionIdFollowUpQueueByItemId({
    path: itemPath(botId, sessionId, itemId), body: { text }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return toQueueItem(data)
}

export async function updateSteerQueueItem(botId: string, sessionId: string, itemId: string, text: string, teamId?: string): Promise<SessionQueueItem> {
  const { data } = await patchBotsByBotIdSessionsBySessionIdSteerQueueByItemId({
    path: itemPath(botId, sessionId, itemId), body: { text }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return toQueueItem(data)
}

export async function deleteFollowUpQueueItem(botId: string, sessionId: string, itemId: string, teamId?: string): Promise<void> {
  await deleteBotsByBotIdSessionsBySessionIdFollowUpQueueByItemId({
    path: itemPath(botId, sessionId, itemId), headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
}

export async function deleteSteerQueueItem(botId: string, sessionId: string, itemId: string, teamId?: string): Promise<void> {
  await deleteBotsByBotIdSessionsBySessionIdSteerQueueByItemId({
    path: itemPath(botId, sessionId, itemId), headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
}

export async function promoteFollowUpQueueItemToSteer(botId: string, sessionId: string, itemId: string, teamId?: string): Promise<SessionQueueItem> {
  const { data } = await postBotsByBotIdSessionsBySessionIdFollowUpQueueByItemIdSteer({
    path: itemPath(botId, sessionId, itemId), headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  })
  return toQueueItem(data)
}

export async function reorderFollowUpQueue(botId: string, sessionId: string, itemId: string, beforeItemId: string, teamId?: string): Promise<SessionQueueItem[]> {
  const { data } = await putBotsByBotIdSessionsBySessionIdFollowUpQueueReorder({
    path: queuePath(botId, sessionId),
    body: { item: { item_id: itemId.trim() }, before: { item_id: beforeItemId.trim() } },
    headers: dataPlaneTeamHeaders(teamId),
    throwOnError: true,
  })
  return toQueueItems(data?.items)
}

export async function reorderSteerQueue(botId: string, sessionId: string, itemId: string, beforeItemId: string, teamId?: string): Promise<SessionQueueItem[]> {
  const { data } = await putBotsByBotIdSessionsBySessionIdSteerQueueReorder({
    path: queuePath(botId, sessionId),
    body: { item: { item_id: itemId.trim() }, before: { item_id: beforeItemId.trim() } },
    headers: dataPlaneTeamHeaders(teamId),
    throwOnError: true,
  })
  return toQueueItems(data?.items)
}
