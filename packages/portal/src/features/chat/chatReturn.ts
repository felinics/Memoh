import { clone, toBinary } from '@bufbuild/protobuf';
import { ChatItemSchema, type ChatItem } from '@memoh/api-sdk';
import { initializationFailed, type ChatSession, type ConversationView } from './chatHistory';

export const RETURN_SNAPSHOT_MAX_ITEMS = 32;
export const RETURN_SNAPSHOT_MAX_BYTES = 128 * 1024;
export const RETURN_SNAPSHOT_TTL_MS = 60_000;

export type ChatReturnTarget = Pick<ChatSession, 'tenantId' | 'userId' | 'conversationId'>;

export interface ChatReturnSnapshot {
  readonly tenantId: string;
  readonly userId: string;
  readonly conversationId: string;
  readonly revertClock: bigint;
  readonly headCommitIndex: bigint;
  readonly items: ChatItem[];
  readonly savedAt: number;
}

const encoder = new TextEncoder();

// The main window owns headings only. Never clone an expanded subtree.
function cloneCommittedItem(item: ChatItem): ChatItem | null {
  if (!item.pos || item.content.case === undefined) return null;
  const content =
    item.content.case === 'work'
      ? { case: 'work' as const, value: { ...item.content.value, openPage: undefined } }
      : item.content;
  return clone(ChatItemSchema, { ...item, progressWork: undefined, content });
}

export function captureReturnSnapshot(
  session: ChatSession,
  saved: ConversationView | null | undefined,
  savedAt: number,
  revisionFloor?: bigint,
): ChatReturnSnapshot | null {
  if (!session.resume || !saved || saved.turnClock <= 0n || initializationFailed(saved)) return null;
  if (revisionFloor !== undefined && saved.revertClock < revisionFloor) return null;

  let totalBytes =
    64 +
    encoder.encode(session.tenantId).byteLength +
    encoder.encode(session.userId).byteLength +
    encoder.encode(session.conversationId).byteLength +
    saved.revertClock.toString().length +
    saved.headCommitIndex.toString().length;
  if (totalBytes > RETURN_SNAPSHOT_MAX_BYTES) return null;

  const tail: ChatItem[] = [];
  for (let i = saved.items.length - 1; i >= 0 && tail.length < RETURN_SNAPSHOT_MAX_ITEMS; i--) {
    const cloned = cloneCommittedItem(saved.items[i]);
    if (!cloned) continue;
    const itemBytes = toBinary(ChatItemSchema, cloned).byteLength;
    if (totalBytes + itemBytes > RETURN_SNAPSHOT_MAX_BYTES) break;
    totalBytes += itemBytes;
    tail.push(cloned);
  }
  if (!tail.length) return null;
  tail.reverse();

  return {
    tenantId: session.tenantId,
    userId: session.userId,
    conversationId: session.conversationId,
    revertClock: saved.revertClock,
    headCommitIndex: saved.headCommitIndex,
    items: tail,
    savedAt,
  };
}

export function matchesReturnTarget(
  snapshot: ChatReturnSnapshot | null | undefined,
  target: ChatReturnTarget,
  minRevision?: bigint,
): snapshot is ChatReturnSnapshot {
  return (
    !!snapshot &&
    snapshot.tenantId === target.tenantId &&
    snapshot.userId === target.userId &&
    snapshot.conversationId === target.conversationId &&
    (minRevision === undefined || snapshot.revertClock < minRevision)
  );
}

export function matchesReturnSession(
  snapshot: ChatReturnSnapshot | null | undefined,
  session: Pick<ChatSession, 'tenantId' | 'userId' | 'conversationId' | 'resume'>,
): snapshot is ChatReturnSnapshot {
  return session.resume && matchesReturnTarget(snapshot, session);
}

export function isReturnSnapshotFresh(
  snapshot: ChatReturnSnapshot | null | undefined,
  session: Pick<ChatSession, 'tenantId' | 'userId' | 'conversationId' | 'resume'>,
  now: number,
  revisionFloor?: bigint,
): snapshot is ChatReturnSnapshot {
  if (!matchesReturnSession(snapshot, session)) return false;
  const age = now - snapshot.savedAt;
  if (age < 0 || age >= RETURN_SNAPSHOT_TTL_MS) return false;
  if (revisionFloor !== undefined && snapshot.revertClock < revisionFloor) return false;
  return snapshot.items.length > 0;
}
