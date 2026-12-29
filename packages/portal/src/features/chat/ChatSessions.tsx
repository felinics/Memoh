import { createContext, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { useConversationDirectory } from './ConversationBrowser';
import { currentTenant, firstSendWindow, type ChatSession } from './chatHistory';
import {
  isReturnSnapshotFresh,
  matchesReturnTarget,
  RETURN_SNAPSHOT_TTL_MS,
  type ChatReturnSnapshot,
  type ChatReturnTarget,
} from './chatReturn';
import {
  currentSession,
  newChatId,
  readUrlConversationId,
  rememberSession,
  syncUrlConversationId,
  type ChatDraft,
} from './chatTurn';
import type { ModelSelection } from './providerApi';

interface ProvisionalChat {
  preview: string;
  sentAt?: number;
}

interface LocalChat {
  selection?: ModelSelection;
  provisional?: ProvisionalChat;
}

function draftPreview(input?: ChatDraft) {
  return input?.draft.trim() || input?.unconfirmed[0]?.draft.trim() || '';
}

function initialState(userId: string | null, tenantId: string | null) {
  if (!userId || !tenantId) return null;
  const { sentAt, ...session } = currentSession(userId, tenantId);
  const local = new Map<string, LocalChat>();
  if (sentAt !== undefined) local.set(session.conversationId, { provisional: { preview: '', sentAt } });
  return {
    session,
    editorKey: 0,
    drafts: new Map<string, ChatDraft>(),
    local,
    unsentId: session.resume ? undefined : session.conversationId,
  };
}

// Read once when the keyed editor mounts. Only departing editors publish,
// so A can read its snapshot before B replaces the slot on unmount.
function createReturnStore(userId: string | null, tenantId: string | null) {
  let slot: ChatReturnSnapshot | null = null;
  let expiryTimer: number | undefined;
  let withdraw: ((target: ChatReturnTarget, revision?: bigint) => void) | undefined;
  function discard() {
    window.clearTimeout(expiryTimer);
    slot = null;
  }
  return {
    discard,
    read(target: ChatSession) {
      return currentTenant(target) && isReturnSnapshotFresh(slot, target, Date.now()) ? slot : null;
    },
    attach(capture: () => ChatReturnSnapshot | null, invalidate: NonNullable<typeof withdraw>) {
      withdraw = invalidate;
      return () => {
        if (withdraw !== invalidate) return;
        withdraw = undefined;
        const next = capture();
        if (!next || next.userId !== userId || next.tenantId !== tenantId || !currentTenant(next)) return;
        discard();
        slot = next;
        expiryTimer = window.setTimeout(discard, Math.max(0, next.savedAt + RETURN_SNAPSHOT_TTL_MS - Date.now()));
      };
    },
    clear(target: ChatReturnTarget, minRevision?: bigint) {
      if (matchesReturnTarget(slot, target, minRevision)) discard();
      withdraw?.(target, minRevision);
    },
  };
}

// The shell outlives the chat route. Keep drafts and the single return snapshot in this tab, never in the query cache.
export function useChatSessions(enabled: boolean, visible: boolean) {
  const userId = useActiveTenantUserId();
  const tenantId = useActiveTenantId();
  const [state, setState] = useState(() => initialState(userId, tenantId));
  const [includeArchived, setIncludeArchived] = useState(false);
  const committed = useRef<typeof state>(null);
  const active = state?.session.userId === userId && state.session.tenantId === tenantId ? state.session : undefined;
  const returnStore = useMemo(() => createReturnStore(enabled ? userId : null, tenantId), [enabled, userId, tenantId]);
  useLayoutEffect(() => returnStore.discard, [returnStore]);
  const provisional = new Map<string, ProvisionalChat>();
  let until = 0;
  if (state && active) {
    for (const [id, chat] of state.local) {
      if (chat.provisional) {
        const { sentAt } = chat.provisional;
        if (sentAt !== undefined) until = Math.max(until, sentAt + firstSendWindow);
        provisional.set(id, chat.provisional);
      } else if (id !== state.unsentId) {
        // New chat reopens the primary draft. Other drafts need a rail entry.
        const preview = draftPreview(state.drafts.get(id));
        if (preview) provisional.set(id, { preview });
      }
    }
  }
  const directory = useConversationDirectory(
    enabled ? active : undefined,
    visible,
    until,
    provisional,
    includeArchived,
    setIncludeArchived,
  );
  const { byId, firstPageStartedAt } = directory;
  const firstSentAt = active && provisional.get(active.conversationId)?.sentAt;
  useLayoutEffect(() => {
    const previous = committed.current;
    committed.current = state;
    if (!state || !active || !currentTenant(active)) return;
    syncUrlConversationId(active.resume ? active.conversationId : null);
    const sentAt = previous?.local.get(previous.session.conversationId)?.provisional?.sentAt;
    if (previous?.session === active && sentAt === firstSentAt) return;
    const sameEditor = previous?.drafts === state.drafts && previous.editorKey === state.editorKey;
    if (!active.resume && sameEditor && sentAt !== undefined) {
      // An in-place rollback must not clear a newer selection in tab storage.
      rememberSession(previous.session, true, sentAt);
    } else rememberSession(active, !active.resume, firstSentAt);
  }, [state, active, firstSentAt]);

  // Sync direct URL navigation (/chat?conversation=<id>) when already mounted.
  useLayoutEffect(() => {
    if (!enabled || !state || !active || !currentTenant(active)) return;
    const urlId = readUrlConversationId();
    if (!urlId || urlId === active.conversationId) return;
    setState((prev) => {
      if (!prev || prev.session.conversationId === urlId) return prev;
      return {
        ...prev,
        session: { ...prev.session, conversationId: urlId, resume: true, listed: byId.has(urlId) },
        editorKey: prev.editorKey + 1,
      };
    });
  }, [enabled, state, active, byId]);

  if (state ? !active : userId && tenantId) {
    setState(initialState(userId, tenantId));
    return null;
  }
  if (!enabled || !state || !active) {
    return null;
  }
  const { drafts, local, unsentId } = state;
  const { conversationId } = active;
  const session = active;
  // Reconcile against the same snapshot the rail renders. A late entry can
  // retire its own shortcut, but only the selected ID can resume a read.
  const found = session.resume && !session.listed && byId.has(conversationId);
  let remaining = local;
  for (const [id, entry] of provisional) {
    if (entry.sentAt === undefined) continue;
    const expired = !entry.preview && firstPageStartedAt >= entry.sentAt + firstSendWindow;
    if (!expired && !byId.has(id)) continue;
    if (remaining === local) remaining = new Map(local);
    remaining.delete(id);
  }
  if (found || remaining !== local) {
    setState({ ...state, local: remaining, session: found ? { ...session, listed: true } : session });
    return null;
  }

  function select(id?: string) {
    if (!currentTenant(session)) return;
    const nextId = id ?? unsentId ?? newChatId();
    if (nextId === conversationId) return;
    const entry = provisional.get(nextId);
    const resume = !!id && (!entry || entry.sentAt !== undefined);
    const input = drafts.get(conversationId);
    const drop = !session.resume && unsentId !== conversationId && !input?.draft.trim() && !input?.unconfirmed.length;
    if (drop) drafts.delete(conversationId);
    setState((prev) => {
      if (prev?.drafts !== drafts || prev.session.conversationId !== conversationId) return prev;
      const next = new Map(prev.local);
      if (drop) next.delete(conversationId);
      return {
        ...prev,
        local: next,
        session: { ...session, conversationId: nextId, resume, listed: resume && byId.has(nextId) },
        // Keep the textarea and any IME composition mounted until the user navigates.
        editorKey: prev.editorKey + 1,
        unsentId: id ? prev.unsentId : nextId,
      };
    });
  }

  function editDraft(selection?: ModelSelection) {
    if (session.listed || !currentTenant(session)) return;
    const input = drafts.get(conversationId);
    const selected = local.get(conversationId)?.selection;
    if (!selection) {
      if (unsentId === conversationId) return;
      const preview = session.resume ? input?.draft.trim() : draftPreview(input);
      if (session.resume ? !preview : preview === (provisional.get(conversationId)?.preview ?? '')) return;
    } else if (
      selected &&
      selected.providerId === selection.providerId &&
      selected.model === selection.model &&
      selected.custom === selection.custom &&
      selected.reasoningEffort === selection.reasoningEffort &&
      selected.serviceTier === selection.serviceTier
    ) {
      return;
    }
    // Keep an empty editor on the missing head until the user restores or types
    // text. Choosing a model alone must not strand the original message.
    if (session.resume && (!input?.unconfirmed.length || input.draft.trim())) return moveToDraft(selection ?? selected);
    setState((prev) => {
      if (prev?.drafts !== drafts || prev.session.conversationId !== conversationId) return prev;
      const next = new Map(prev.local);
      if (selection) next.set(conversationId, { ...next.get(conversationId), selection });
      return { ...prev, local: next };
    });
  }

  // An unknown submission stays with the remote ID. Only a rejection moves
  // its original input and error along with the current editor text.
  function moveToDraft(selection?: ModelSelection, rejected?: ProvisionalChat) {
    const id = newChatId();
    const input = drafts.get(conversationId);
    const keepPending = !rejected && !!input?.unconfirmed.length;
    if (input && (rejected || input.draft)) {
      drafts.set(id, rejected ? input : { draft: input.draft, unconfirmed: [] });
      if (keepPending) drafts.set(conversationId, { ...input, draft: '' });
      else drafts.delete(conversationId);
    }
    returnStore.clear(session);
    setState((prev) => {
      if (prev?.drafts !== drafts) return prev;
      const selected = prev.session.conversationId === conversationId;
      const pending = prev.local.get(conversationId)?.provisional;
      if (rejected ? pending !== rejected : !selected) return prev;
      const next = new Map(prev.local);
      if (!keepPending) {
        const sentAt = pending?.sentAt;
        if (!rejected && sentAt !== undefined && firstPageStartedAt < sentAt + firstSendWindow) {
          next.set(conversationId, { provisional: { preview: '', sentAt } });
        } else next.delete(conversationId);
      }
      next.set(id, { selection });
      return {
        ...prev,
        local: next,
        unsentId: prev.unsentId ?? id,
        session: selected ? { ...prev.session, conversationId: id, resume: false, listed: false } : prev.session,
      };
    });
  }

  // Admission and directory visibility are separate: Redis can hold a first
  // message before the worker has created its PostgreSQL conversation.
  function onFirstSend(text: string) {
    const provisional = { preview: text, sentAt: Date.now() };
    // A rejected input belongs to a separate local draft once another send starts.
    const input = drafts.get(conversationId);
    const separate = input?.unconfirmed.length ? newChatId() : undefined;
    if (separate && input) {
      drafts.set(separate, { draft: '', unconfirmed: input.unconfirmed });
      drafts.set(conversationId, { draft: input.draft, unconfirmed: [] });
    }
    returnStore.clear(session);
    flushSync(() => {
      setState((prev) => {
        if (prev?.drafts !== drafts) return prev;
        const next = new Map(prev.local);
        const selection = next.get(conversationId)?.selection;
        if (separate) next.set(separate, { selection });
        next.set(conversationId, { selection, provisional });
        return {
          ...prev,
          local: next,
          unsentId: prev.unsentId === conversationId ? undefined : prev.unsentId,
          session:
            prev.session.conversationId === conversationId
              ? { ...prev.session, resume: true, listed: false }
              : prev.session,
        };
      });
    });
    return () => {
      const latest = committed.current;
      const entry = latest?.local.get(conversationId);
      if (!currentTenant(session) || latest?.drafts !== drafts || entry?.provisional !== provisional) return false;
      if (!drafts.has(conversationId)) return false;
      flushSync(() => moveToDraft(entry.selection, provisional));
      return true;
    };
  }

  function onDeleted(deletedId: string) {
    if (deletedId === conversationId) select();
  }

  return {
    session,
    editorKey: state.editorKey,
    drafts,
    select,
    onDeleted,
    selection: local.get(conversationId)?.selection,
    editDraft,
    onFirstSend,
    directory,
    returnStore,
  };
}

export const ChatSessions = createContext<ReturnType<typeof useChatSessions>>(null);
