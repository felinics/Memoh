import { isApiErrorCode } from '@memoh/api-sdk';
import { Button, IconButton, Textarea, cn, composerSurfaceClass } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { ArrowLeft, ArrowUp, Bot, Minimize2, Paperclip, Play, Plus, Settings2, Square, X } from 'lucide-react';
import {
  useCallback,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ClipboardEvent,
  type ContextType,
} from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { TURN_QUEUE_FULL_CODE } from '#shared/api/errors';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { ChatAskForm } from './ChatAskForm';
import { ControlReceipts, PendingSteerCard } from './ChatControls';
import {
  ACCEPTED_CHAT_FILE_TYPES,
  ComposerAttachmentStrip,
  MAX_CHAT_ATTACHMENT_BYTES,
  MAX_CHAT_ATTACHMENTS,
  type StagedAttachment,
} from './ChatMedia';
import type { ChatSessions } from './ChatSessions';
import { ChatStatusMetrics } from './ChatStatusMetrics';
import { ChatTranscript } from './ChatTranscript';
import { SubagentStrip, useSubagentChildren } from './SubagentWidgets';
import { useChatWorkspace } from './ChatWorkspace';
import { ModelStatus, TargetPicker, queryError } from './ModelPicker';
import { chatClient, initializationFailed, invalidateSubagentDirectory } from './chatHistory';
import {
  captureReturnSnapshot,
  matchesReturnTarget,
  RETURN_SNAPSHOT_TTL_MS,
  type ChatReturnSnapshot,
} from './chatReturn';
import { newChatId, savedRows, useChatTurn, type ChatRow } from './chatTurn';
import { modelChange, useChatProviders, useHttpModel, type ModelSelection } from './providerApi';

const emptyRows: ChatRow[] = [];

export function ChatPage({ chats }: { chats: NonNullable<ContextType<typeof ChatSessions>> }) {
  const { session, select, drafts, selection, editDraft, onFirstSend, returnStore } = chats;
  const m = useMessages();
  const { formatError, formatErrorCode } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const providers = useChatProviders();
  const turn = useChatTurn(session, drafts, onFirstSend, chats.directory.byId.get(session.conversationId));
  const { history, older, live, draft, missing, onWorkConflict, revisionFloor, sentVersion } = turn;
  const [initialSentVersion] = useState(sentVersion);
  const [returnSnapshot, setReturnSnapshot] = useState(() => returnStore.read(session));
  const [composing, setComposing] = useState(false);
  const [attachments, setAttachments] = useState<StagedAttachment[]>([]);
  const [draggingFiles, setDraggingFiles] = useState(false);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const composerFormRef = useRef<HTMLFormElement | null>(null);
  const attachmentsRef = useRef<StagedAttachment[]>([]);
  attachmentsRef.current = attachments;
  useEffect(() => {
    return () => {
      for (const item of attachmentsRef.current) {
        if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
      }
    };
  }, []);
  const awaitingDispatch = turn.controlError === 'dispatch';
  const receipts = awaitingDispatch ? turn.receipts.filter((receipt) => receipt.result) : turn.receipts;
  const replacing = history.data && revisionFloor !== undefined && history.data.revertClock < revisionFloor;
  const saved = missing || replacing ? null : history.data;
  const startFailed = initializationFailed(saved);
  const hiddenTarget = turn.accessLost;
  const targetInvalid = hiddenTarget || startFailed;
  const fixed = hiddenTarget || replacing ? undefined : saved?.providerId ? saved : (live?.target ?? saved);
  const restoring = session.resume && !fixed && !missing && !targetInvalid;
  const returnWithdrawn =
    returnSnapshot !== null &&
    (hiddenTarget ||
      missing ||
      startFailed ||
      sentVersion !== initialSentVersion ||
      !!saved ||
      !!live ||
      (revisionFloor !== undefined && returnSnapshot.revertClock < revisionFloor));
  const activeReturn = returnSnapshot && !returnWithdrawn ? returnSnapshot : null;
  const returnRows = useMemo(() => (activeReturn ? savedRows(activeReturn.items) : emptyRows), [activeReturn]);
  const target = useHttpModel(
    providers,
    restoring || targetInvalid ? undefined : (fixed ?? selection),
    fixed ? 'bound' : 'chat',
    turn.thinkingBudgetTokens,
  );
  const needsProvider =
    !targetInvalid &&
    !restoring &&
    !history.isError &&
    target.providersReady &&
    !target.valid &&
    !target.providerOptions.some((p) => !p.needsRefresh);
  const manageProviders = (
    <Button
      variant={fixed ? 'ghost' : 'primary'}
      size="sm"
      onClick={() => void navigate({ href: ossPortalHref.settings('providers') })}
    >
      <Settings2 size={14} aria-hidden="true" />
      {m.chat_turn_manage()}
    </Button>
  );
  const hasProviderChoice = !!fixed || !!selection || target.providerOptions.length > 0;
  const canSwitchLiveConfig =
    !!saved?.turnOpen &&
    !!saved.activeMessageId &&
    !!saved.turnClock &&
    !turn.stopping &&
    !turn.waitingTurn &&
    !turn.systemTurn &&
    !turn.unknownTurn;
  const pickerDisabled =
    targetInvalid ||
    !!activeReturn ||
    restoring ||
    turn.waitingTurn ||
    turn.systemTurn ||
    turn.unknownTurn ||
    (canSwitchLiveConfig
      ? turn.stopping || !!turn.unconfirmed || !!turn.controlErrorId
      : turn.busy || !!live || !!saved?.turnOpen);
  const workspace = useChatWorkspace(
    session,
    !target.isAcp &&
      (!fixed ? !session.resume : !!saved?.turnClock) &&
      hasProviderChoice &&
      !targetInvalid &&
      !activeReturn &&
      !restoring,
    fixed
      ? {
          boundWorkspace: saved?.workspaceId
            ? { workspaceId: saved.workspaceId, workingDirectory: saved.workingDirectory || '.' }
            : undefined,
          disabled: pickerDisabled,
          onApplyWorkspace: (action) => {
            void turn.submitControl({
              case: 'config',
              value: {
                workspaceId: action.workspaceId,
                workingDirectory: action.workingDirectory,
                clearWorkspace: !!action.clearWorkspace,
                resume: canSwitchLiveConfig,
              },
            });
          },
        }
      : undefined,
  );
  const readyAttachments = useMemo(
    () => attachments.flatMap((item) => (item.attachment && !item.uploading && !item.error ? [item.attachment] : [])),
    [attachments],
  );
  const uploadingAttachments = attachments.some((item) => item.uploading);
  const hasAttachmentErrors = attachments.some((item) => !!item.error);
  const canSend =
    !targetInvalid &&
    !activeReturn &&
    (!session.resume || !!saved?.turnClock) &&
    !history.isError &&
    target.valid &&
    workspace.ready &&
    !turn.busy &&
    !uploadingAttachments &&
    !hasAttachmentErrors &&
    (!!draft.trim() || readyAttachments.length > 0);
  // Discard an open submenu if its original target has changed.
  const pickerKey = saved
    ? [
        saved.turnClock,
        saved.providerId,
        saved.model,
        saved.reasoningEffort,
        saved.serviceTier,
        JSON.stringify(saved.acpConfigOverrides ?? {}),
      ].join(':')
    : fixed
      ? 'live'
      : 'draft';

  const refresh = () => void turn.refresh();
  const historyBusy = history.fetchStatus !== 'idle';

  const captureRef = useRef<() => ChatReturnSnapshot | null>(() => null);
  useLayoutEffect(() => {
    captureRef.current = () =>
      targetInvalid || missing ? null : captureReturnSnapshot(session, saved, Date.now(), revisionFloor);
  }, [missing, revisionFloor, saved, session, targetInvalid]);
  useLayoutEffect(
    () =>
      returnStore.attach(
        () => captureRef.current(),
        (target, revision) => {
          setReturnSnapshot((prev) => (matchesReturnTarget(prev, target, revision) ? null : prev));
        },
      ),
    [returnStore],
  );
  useEffect(() => {
    if (!returnSnapshot) return;
    if (returnWithdrawn) {
      setReturnSnapshot(null);
      return;
    }
    const timer = window.setTimeout(
      () => setReturnSnapshot(null),
      returnSnapshot.savedAt + RETURN_SNAPSHOT_TTL_MS - Date.now(),
    );
    return () => window.clearTimeout(timer);
  }, [returnSnapshot, returnWithdrawn]);

  useEffect(() => {
    if (saved || hiddenTarget || missing || startFailed || sentVersion !== initialSentVersion) {
      returnStore.clear(session);
    } else if (revisionFloor !== undefined) {
      returnStore.clear(session, revisionFloor);
    }
  }, [saved, hiddenTarget, initialSentVersion, missing, returnStore, revisionFloor, sentVersion, session, startFailed]);

  const handleWorkConflict = useCallback(
    (rev: bigint) => {
      onWorkConflict(rev);
      returnStore.clear(
        { tenantId: session.tenantId, userId: session.userId, conversationId: session.conversationId },
        rev + 1n,
      );
    },
    [onWorkConflict, returnStore, session.conversationId, session.tenantId, session.userId],
  );

  function draftAlert() {
    if (turn.turnError == null) return m.chat_turn_interrupted();
    const message = formatError(turn.turnError);
    return isApiErrorCode(turn.turnError, TURN_QUEUE_FULL_CODE) ? message : `${m.chat_turn_interrupted()} ${message}`;
  }

  function chooseModel(next: ModelSelection) {
    if (pickerDisabled) return;
    if (!fixed) {
      if (session.listed) return;
      editDraft(next);
      return;
    }
    const change = modelChange(target, next);
    if (change) void turn.submitControl({ case: 'config', value: { ...change, resume: canSwitchLiveConfig } });
    else if (turn.controlErrorId) turn.dismissControlError();
  }

  const directoryEntry = chats.directory.byId.get(session.conversationId);
  const { isSubagent } = turn;
  const showPendingAsk = !targetInvalid && !!saved && turn.pendingAsks.length > 0;
  const parentConversationId = saved?.parentConversationId?.trim() ?? '';
  const headerTitle =
    saved?.title?.trim() || directoryEntry?.title?.trim() || directoryEntry?.preview?.trim() || m.chat_nav_label();
  const latestSubagentEventKey = useMemo(() => {
    const findLatest = (rows: readonly ChatRow[]) => {
      for (let i = rows.length - 1; i >= 0; i--) {
        const row = rows[i];
        if (row.content.case !== 'subagentEvent') continue;
        const pos = row.pos ? `${row.pos.commitIndex}:${row.pos.partIndex}` : row.key;
        const ev = row.content.value;
        return `${pos}:${ev.kind}:${ev.subagentId}:${ev.askId}`;
      }
      return '';
    };
    return findLatest(turn.tailItems) || findLatest(turn.stableItems);
  }, [turn.stableItems, turn.tailItems]);
  const lastSubagentEventRef = useRef<{ scopeKey: string; eventKey: string }>({ scopeKey: '', eventKey: '' });
  const tenantId = session.tenantId;
  const userId = session.userId;
  const conversationId = session.conversationId;
  const hasSaved = Boolean(saved);
  const subagentScopeKey = `${tenantId}:${userId}:${conversationId}`;
  useEffect(() => {
    if (hiddenTarget || !hasSaved) return;
    const prev = lastSubagentEventRef.current;
    if (prev.scopeKey !== subagentScopeKey) {
      lastSubagentEventRef.current = { scopeKey: subagentScopeKey, eventKey: latestSubagentEventKey };
      return;
    }
    if (!latestSubagentEventKey || prev.eventKey === latestSubagentEventKey) return;
    lastSubagentEventRef.current = { scopeKey: subagentScopeKey, eventKey: latestSubagentEventKey };
    invalidateSubagentDirectory(queryClient, { tenantId, userId }, conversationId);
  }, [conversationId, hasSaved, hiddenTarget, latestSubagentEventKey, queryClient, subagentScopeKey, tenantId, userId]);
  const subagentsQuery = useSubagentChildren(
    session,
    session.conversationId,
    !hiddenTarget && !!saved && ((directoryEntry?.childCount ?? 0) > 0 || !!latestSubagentEventKey),
    chats.directory.includeArchived,
  );
  const subagents = subagentsQuery.items;
  const authoritativeChildCount =
    directoryEntry?.childCount !== undefined && directoryEntry.childCount > 0 ? directoryEntry.childCount : undefined;
  const showIdleControls =
    !targetInvalid &&
    !activeReturn &&
    !replacing &&
    !live &&
    !turn.busy &&
    !saved?.turnOpen &&
    !turn.waitingTurn &&
    (turn.canResume || turn.canCompact);
  const canEditHistory =
    !targetInvalid &&
    !activeReturn &&
    !replacing &&
    !live &&
    !turn.busy &&
    !saved?.turnOpen &&
    !turn.waitingTurn &&
    !!saved?.turnClock;
  const activeModelWindow = target.models?.get(target.model)?.contextWindow;

  // Text can precede the missing head (typing during submission) or follow it
  // (editing or restoring). Promote the same editable draft in either order.
  const promoteDraft = useEffectEvent(editDraft);
  useLayoutEffect(() => {
    if (missing && !targetInvalid && !session.listed && draft.trim()) promoteDraft();
  }, [missing, targetInvalid, session.listed, draft]);

  function setDraft(text: string) {
    if (targetInvalid) return;
    turn.setDraft(text);
    if (!session.resume) editDraft();
  }

  const stageFiles = useCallback(
    (fileList: FileList | readonly File[]) => {
      const incoming = Array.from(fileList);
      if (!incoming.length) return;
      const available = Math.max(0, MAX_CHAT_ATTACHMENTS - attachmentsRef.current.length);
      const batch = incoming.slice(0, available);
      if (!batch.length) return;
      for (const file of batch) {
        const id = newChatId();
        const isImage = file.type.startsWith('image/');
        const previewUrl = isImage ? URL.createObjectURL(file) : undefined;
        if (file.size > MAX_CHAT_ATTACHMENT_BYTES) {
          setAttachments((prev) => [
            ...prev,
            {
              id,
              name: file.name || m.chat_media_imageLabel(),
              kind: isImage ? 'image' : 'file',
              mimeType: file.type,
              sizeBytes: file.size,
              previewUrl,
              uploading: false,
              error: m.chat_media_tooLarge(),
            },
          ]);
          continue;
        }
        setAttachments((prev) => [
          ...prev,
          {
            id,
            name: file.name || m.chat_media_imageLabel(),
            kind: isImage ? 'image' : 'file',
            mimeType: file.type,
            sizeBytes: file.size,
            previewUrl,
            uploading: true,
          },
        ]);
        void file
          .arrayBuffer()
          .then((buffer) =>
            chatClient.uploadAttachment(
              {
                filename: file.name || 'attachment',
                contentType: file.type || 'application/octet-stream',
                data: new Uint8Array(buffer),
              },
              { headers: { [TENANT_ID_HEADER]: session.tenantId } },
            ),
          )
          .then((res) => {
            const uploaded = res.attachment;
            setAttachments((prev) =>
              prev.map((item) =>
                item.id === id
                  ? {
                      ...item,
                      kind: uploaded?.kind === 'image' ? 'image' : 'file',
                      mimeType: uploaded?.mimeType || item.mimeType,
                      name: uploaded?.name || item.name,
                      attachment: uploaded,
                      uploading: false,
                      error: uploaded ? undefined : m.chat_media_uploadFailed(),
                    }
                  : item,
              ),
            );
          })
          .catch((err: unknown) => {
            setAttachments((prev) =>
              prev.map((item) => (item.id === id ? { ...item, uploading: false, error: formatError(err) } : item)),
            );
          });
      }
    },
    [formatError, m, session.tenantId],
  );

  const removeAttachment = useCallback((id: string) => {
    setAttachments((prev) => {
      const targetItem = prev.find((item) => item.id === id);
      if (targetItem?.previewUrl) URL.revokeObjectURL(targetItem.previewUrl);
      return prev.filter((item) => item.id !== id);
    });
  }, []);

  function handlePaste(event: ClipboardEvent<HTMLTextAreaElement>) {
    const files = Array.from(event.clipboardData.files);
    if (!files.length) return;
    event.preventDefault();
    stageFiles(files);
  }

  function submit() {
    if (!canSend || !target.canSubmit() || !workspace.canSubmit()) return;
    const outgoing = readyAttachments;
    if (attachments.length > 0) {
      for (const item of attachments) {
        if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
      }
      setAttachments([]);
    }
    void turn.send(
      {
        providerId: target.providerId,
        model: fixed ? target.model : target.model.trim(),
        ...(fixed
          ? {}
          : target.isAcp
            ? { acpConfigOverrides: target.acpConfigOverrides ?? {} }
            : { reasoningEffort: selection?.reasoningEffort, serviceTier: selection?.serviceTier }),
      },
      target.isAcp ? undefined : workspace.binding,
      outgoing,
    );
  }

  const awaitingProviders = !fixed && !selection && providers.isPending;
  const coldHistoryError = !fixed && history.isError && !activeReturn && !draft && !composing;
  const canTypeEarly = (!session.resume && awaitingProviders) || (!!session.listed && !fixed && !missing);
  const showComposer =
    !targetInvalid &&
    !coldHistoryError &&
    (hasProviderChoice ? !restoring || !!session.listed : canTypeEarly || (!fixed && (!!draft || composing)));

  useEffect(() => {
    const form = composerFormRef.current;
    if (!showComposer || !form) return;
    function onDragOver(event: globalThis.DragEvent) {
      if (!event.dataTransfer?.types.includes('Files')) return;
      event.preventDefault();
      setDraggingFiles(true);
    }
    function onDragLeave(event: globalThis.DragEvent) {
      if (!form?.contains(event.relatedTarget as Node | null)) {
        setDraggingFiles(false);
      }
    }
    function onDrop(event: globalThis.DragEvent) {
      if (!event.dataTransfer?.files.length) return;
      event.preventDefault();
      setDraggingFiles(false);
      stageFiles(event.dataTransfer.files);
    }
    form.addEventListener('dragover', onDragOver);
    form.addEventListener('dragleave', onDragLeave);
    form.addEventListener('drop', onDrop);
    return () => {
      form.removeEventListener('dragover', onDragOver);
      form.removeEventListener('dragleave', onDragLeave);
      form.removeEventListener('drop', onDrop);
    };
  }, [showComposer, stageFiles]);

  let status: string | undefined;
  const phase = saved?.phase || live?.phase;
  if (hiddenTarget) status = undefined;
  else if (activeReturn) status = !history.isError || historyBusy ? m.chat_turn_verifying() : undefined;
  else if (turn.stopping) status = m.chat_turn_stopping();
  else if (live?.configuring && live.phase === 'submitting') status = m.chat_control_checking();
  else if (live?.phase === 'submitting' || turn.appending) status = m.chat_turn_sending();
  else if (live?.phase === 'reconnecting' || turn.reconnecting) status = m.chat_turn_reconnecting();
  else if (live?.phase === 'syncing' && !history.isPaused) status = m.chat_turn_syncing();
  else if (!history.isError && (restoring || (!fixed && providers.isPending))) status = m.common_loading();
  else if (phase === 'compacting') status = m.chat_control_compacting();
  else if (phase === 'executing') status = m.chat_turn_executing();
  else if (turn.systemTurn) status = m.chat_turn_continuing();
  else if (turn.waitingTurn) status = m.chat_turn_waiting();
  else if (phase === 'queued') status = m.chat_turn_queued();
  else if (phase === 'streaming' || phase === 'running') status = m.chat_turn_generating();
  else if (!live && turn.unknownTurn && !startFailed && !history.isError) status = m.chat_turn_open();

  return (
    <section className="flex h-full min-h-0 flex-col bg-page text-ink">
      <header className="flex shrink-0 items-center justify-between gap-2 px-4 py-3 sm:px-6">
        <div className="flex min-w-0 items-center gap-2">
          {isSubagent && parentConversationId && (
            <Button
              size="xs"
              variant="ghost"
              onClick={() => select(parentConversationId)}
              data-testid="subagent-back-to-parent"
            >
              <ArrowLeft size={14} aria-hidden="true" />
              {m.chat_subagent_backToParent()}
            </Button>
          )}
          {isSubagent && (
            <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-accent/15 px-2 py-0.5 text-[11px] font-medium text-accent">
              <Bot size={11} aria-hidden="true" />
              {m.chat_subagent_badge()}
            </span>
          )}
          <h1 className="truncate text-[16px] font-medium tracking-[-0.02em]" dir="auto">
            {headerTitle}
          </h1>
        </div>
        <Button size="sm" variant="secondary" onClick={() => select()}>
          <Plus size={15} aria-hidden="true" />
          {m.chat_turn_new()}
        </Button>
      </header>
      {!hiddenTarget &&
        !activeReturn &&
        (subagents.length > 0 || subagentsQuery.hasNextPage || subagentsQuery.isFetchNextPageError) && (
          <SubagentStrip
            items={subagents}
            totalCount={authoritativeChildCount}
            hasNextPage={subagentsQuery.hasNextPage}
            isFetchingNextPage={subagentsQuery.isFetchingNextPage}
            isFetchNextPageError={subagentsQuery.isFetchNextPageError}
            onLoadMore={() => void subagentsQuery.fetchNextPage({ cancelRefetch: false })}
            onSelect={(id) => select(id)}
          />
        )}
      <ChatTranscript
        session={session}
        revertClock={activeReturn ? activeReturn.revertClock : hiddenTarget ? 0n : (saved?.revertClock ?? 0n)}
        headCommitIndex={
          activeReturn ? activeReturn.headCommitIndex : hiddenTarget ? 0n : (saved?.headCommitIndex ?? 0n)
        }
        nextBefore={activeReturn || hiddenTarget ? undefined : saved?.nextBefore}
        stableItems={activeReturn ? returnRows : hiddenTarget || replacing ? emptyRows : turn.stableItems}
        tailItems={activeReturn || hiddenTarget || replacing ? emptyRows : turn.tailItems}
        readOnly={!!activeReturn || hiddenTarget || !!replacing}
        sentVersion={sentVersion}
        onWorkConflict={handleWorkConflict}
        onAccessLost={turn.onAccessLost}
        status={status}
        onOlder={activeReturn || hiddenTarget || replacing ? undefined : turn.onOlder}
        loadingOlder={activeReturn || hiddenTarget || replacing ? false : older.fetchStatus !== 'idle'}
        canEditHistory={canEditHistory}
        historyActionPending={turn.historyActionPending}
        onRevert={turn.revertConversation}
        onRevertAndEdit={async (targetIndex, text) => {
          const ok = await turn.revertConversation(targetIndex, false);
          if (ok) turn.setDraft(text);
        }}
        onFork={async (targetIndex) => {
          const newId = await turn.forkConversation(targetIndex);
          if (newId) select(newId);
        }}
        onSelectConversation={(id) => select(id)}
      >
        {hiddenTarget ? (
          history.isError ? (
            <QueryErrorState compact error={history.error} onRetry={refresh} retrying={history.isFetching} />
          ) : (
            <div className="flex flex-col items-center gap-3 text-center">
              <p role="alert" className="text-[14px] text-danger">
                {m.settings_accessDeniedTitle()}
              </p>
            </div>
          )
        ) : history.isError && !fixed && !activeReturn ? (
          <QueryErrorState compact error={history.error} onRetry={refresh} retrying={history.isFetching} />
        ) : !fixed && !activeReturn && !restoring && providers.isError && !providers.data ? (
          queryError(providers, true)
        ) : !fixed && !activeReturn && !status ? (
          <div className="flex flex-col items-center gap-3 text-center">
            <img src={memohLogoUrl} alt="" className="size-10 opacity-85 select-none" />
            <h2 className="text-[18px] font-medium tracking-[-0.02em]">
              {needsProvider ? m.chat_turn_setup() : m.chat_turn_welcome()}
            </h2>
            {(needsProvider || target.effortUnavailable) && manageProviders}
          </div>
        ) : null}
      </ChatTranscript>
      <div className="mx-auto flex max-h-[60%] w-full max-w-3xl shrink-0 flex-col gap-2 overflow-y-auto px-3 pt-2 pb-3 sm:px-6 sm:pb-5">
        {!targetInvalid && !activeReturn && !!saved?.pending.length && (
          <PendingSteerCard
            pending={saved.pending}
            cancellingId={turn.cancellingPendingId}
            onCancel={(id) => void turn.cancelPendingInput(id)}
          />
        )}
        {!targetInvalid && !activeReturn && turn.historyActionError !== null && (
          <div role="alert" className="flex items-center justify-between gap-2 px-2 text-[13px] text-danger">
            <span>{formatError(turn.historyActionError)}</span>
            <IconButton size="xs" label={m.common_close()} onClick={turn.dismissHistoryActionError}>
              <X size={14} aria-hidden="true" />
            </IconButton>
          </div>
        )}
        {!targetInvalid && !activeReturn && turn.observation.isError && !history.isError && (
          <InlineRefreshErrorBanner
            error={turn.observation.error}
            onRetry={() => void turn.observation.refetch()}
            retrying={turn.observation.isFetching}
          />
        )}
        {!targetInvalid && !activeReturn && turn.errorCode && (
          <p role="alert" className="px-2 text-[13px] text-danger">
            {formatErrorCode(turn.errorCode, m.chat_control_failed())}
          </p>
        )}
        {!targetInvalid && !activeReturn && !!receipts.length && <ControlReceipts turn={{ ...turn, receipts }} />}
        {!targetInvalid && !activeReturn && (turn.unconfirmed || turn.unknownTurn) && !history.isError && (
          <div role="alert" className="flex flex-wrap items-center gap-2 px-2 text-[13px] text-ink-2">
            <span className="min-w-0 flex-[1_1_14rem]">
              {turn.unconfirmed ? m.chat_control_unconfirmed() : m.chat_turn_open()}
            </span>
            <Button size="xs" disabled={historyBusy} onClick={refresh}>
              {m.common_refresh()}
            </Button>
            {turn.unconfirmed && (
              <Button
                size="xs"
                disabled={!!live || historyBusy || !saved || saved.turnOpen}
                onClick={turn.confirmSettings}
              >
                {m.common_confirm()}
              </Button>
            )}
          </div>
        )}
        {!targetInvalid && !activeReturn && turn.controlError && (
          <div role="alert" className="flex items-center justify-between gap-2 px-2 text-[13px] text-danger">
            {awaitingDispatch ? (
              <>
                <span className="flex-1">{m.chat_control_received()}</span>
                <Button size="xs" disabled={historyBusy} onClick={refresh}>
                  {m.common_refresh()}
                </Button>
              </>
            ) : (
              <span>{formatError(turn.controlError)}</span>
            )}
            <IconButton size="xs" label={m.common_close()} onClick={turn.dismissControlError}>
              <X size={14} aria-hidden="true" />
            </IconButton>
          </div>
        )}
        {startFailed && (
          <p role="alert" className="px-2 text-[13px] text-danger">
            {m.chat_turn_startFailed()}
          </p>
        )}
        {!targetInvalid && !activeReturn && turn.stopError && (
          <p role="alert" className="px-2 text-[13px] text-danger">
            {formatError(turn.stopError)}
          </p>
        )}
        {history.isError && !hiddenTarget && (fixed || activeReturn) && (
          <InlineRefreshErrorBanner error={history.error} onRetry={refresh} retrying={historyBusy} />
        )}
        {!targetInvalid && !activeReturn && !history.isError && live?.phase === 'retained' && (
          <div role="alert" className="flex items-center gap-2 px-2 text-[13px] text-danger">
            {m.chat_turn_interrupted()}
            <Button size="xs" onClick={refresh}>
              {m.common_retry()}
            </Button>
          </div>
        )}
        {!targetInvalid && !activeReturn && older.isError && !history.isError && (
          <InlineRefreshErrorBanner error={older.error} onRetry={turn.onOlder} retrying={older.isFetching} />
        )}
        {!targetInvalid && !activeReturn && turn.recoverable && !history.isError && (
          <p role="alert" className="px-2 text-[13px] leading-5 text-danger">
            {draftAlert()}
          </p>
        )}
        {!targetInvalid && !activeReturn && turn.recoverable && (
          <details className="px-2 text-[13px] text-ink-2">
            <summary className="cursor-pointer">{m.chat_turn_previous()}</summary>
            <p className="max-h-28 overflow-y-auto whitespace-pre-wrap [overflow-wrap:anywhere]">{turn.recoverable}</p>
            {!restoring && (
              <Button size="xs" disabled={!!draft || turn.busy} onClick={turn.restore}>
                {m.chat_turn_restore()}
              </Button>
            )}
          </details>
        )}
        {!targetInvalid && (!providers.isError || fixed || providers.data) && (
          <ModelStatus target={target} bound={!!fixed} />
        )}
        {!targetInvalid && fixed && needsProvider && manageProviders}
        {showPendingAsk && isSubagent && (
          <div
            data-testid="subagent-pending-ask-notice"
            className="flex flex-wrap items-center justify-between gap-2 rounded-[10px] border border-warning/30 bg-warning/10 px-3 py-2 text-[13px] text-ink"
          >
            <span>{m.chat_subagent_pendingAskNotice()}</span>
            {parentConversationId && (
              <Button size="xs" variant="secondary" onClick={() => select(parentConversationId)}>
                <ArrowLeft size={13} aria-hidden="true" />
                {m.chat_subagent_backToParent()}
              </Button>
            )}
          </div>
        )}
        {showPendingAsk && !isSubagent && (
          <ChatAskForm
            pendingAsks={turn.pendingAsks}
            revertClock={saved.revertClock}
            canSubmitSession={turn.canAnswerAsk}
            idle={!saved.turnOpen && !live && !turn.busy}
            onSubmit={turn.submitAskResponse}
          />
        )}
        {showComposer && (
          <form
            ref={composerFormRef}
            className={cn(
              composerSurfaceClass(),
              'flex flex-col gap-2 p-2 focus-within:border-control-border-focus',
              draggingFiles && 'border-accent ring-2 ring-accent/25',
            )}
            onSubmit={(event) => {
              event.preventDefault();
              submit();
            }}
          >
            <input
              ref={fileInputRef}
              type="file"
              multiple
              accept={ACCEPTED_CHAT_FILE_TYPES}
              className="hidden"
              aria-label={m.chat_media_attach()}
              onChange={(event) => {
                if (event.target.files) stageFiles(event.target.files);
                event.target.value = '';
              }}
            />
            <ComposerAttachmentStrip items={attachments} onRemove={removeAttachment} />
            <Textarea
              variant="composer"
              autoResize
              rows={1}
              value={draft}
              onChange={(event) => setDraft(event.target.value)}
              onPaste={handlePaste}
              onCompositionStart={() => setComposing(true)}
              onCompositionEnd={() => setComposing(false)}
              onKeyDown={(event) => {
                if (event.key !== 'Enter' || event.shiftKey || event.nativeEvent.isComposing || event.keyCode === 229)
                  return;
                if (window.matchMedia('(pointer: coarse)').matches) return;
                event.preventDefault();
                if (!event.repeat) submit();
              }}
              aria-label={m.chat_turn_message()}
              placeholder={m.chat_turn_message()}
              className="max-h-[25dvh] min-h-9 w-full px-2.5 pt-1.5 text-[16px] leading-6 sm:text-[14.5px]"
            />
            {workspace.control}
            <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
              <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                <IconButton
                  size="sm"
                  label={m.chat_media_attach()}
                  disabled={turn.busy || attachments.length >= MAX_CHAT_ATTACHMENTS}
                  onClick={() => fileInputRef.current?.click()}
                >
                  <Paperclip size={16} aria-hidden="true" />
                </IconButton>
                <TargetPicker key={pickerKey} target={target} disabled={pickerDisabled} onChange={chooseModel} />
                {!targetInvalid && !activeReturn && (
                  <ChatStatusMetrics usage={saved?.latestUsage} fallbackContextWindow={activeModelWindow} />
                )}
                {showIdleControls && (
                  <div className="flex flex-wrap items-center gap-1">
                    {turn.canResume && (
                      <Button
                        type="button"
                        size="xs"
                        variant="ghost"
                        disabled={turn.busy || turn.historyActionPending}
                        onClick={() => void turn.submitControl({ case: 'resume', value: {} })}
                      >
                        <Play size={12} aria-hidden="true" />
                        {m.chat_control_resume()}
                      </Button>
                    )}
                    {turn.canCompact && (
                      <>
                        <Button
                          type="button"
                          size="xs"
                          variant="ghost"
                          disabled={turn.busy || turn.historyActionPending}
                          onClick={() => void turn.submitControl({ case: 'compact', value: { resume: false } })}
                        >
                          <Minimize2 size={12} aria-hidden="true" />
                          {m.chat_control_compact()}
                        </Button>
                        <Button
                          type="button"
                          size="xs"
                          variant="ghost"
                          disabled={turn.busy || turn.historyActionPending}
                          onClick={() => void turn.submitControl({ case: 'compact', value: { resume: true } })}
                        >
                          {m.chat_control_compactAndResume()}
                        </Button>
                      </>
                    )}
                  </div>
                )}
              </div>
              <div className="flex shrink-0 items-center gap-1">
                {turn.stop && !targetInvalid && !activeReturn && (
                  <Button
                    key={turn.stopId}
                    type="button"
                    disabled={turn.stopDisabled}
                    variant="secondary"
                    size="sm"
                    className="size-9 p-0"
                    aria-label={m.chat_turn_stop()}
                    title={m.chat_turn_stop()}
                    onClick={turn.stop}
                  >
                    <Square size={13} fill="currentColor" aria-hidden="true" />
                  </Button>
                )}
                <Button
                  key="send"
                  type="submit"
                  variant="primary"
                  size="sm"
                  className="size-9 p-0"
                  aria-label={m.chat_turn_send()}
                  title={m.chat_turn_send()}
                  disabled={!canSend}
                >
                  <ArrowUp size={18} aria-hidden="true" />
                </Button>
              </div>
            </div>
          </form>
        )}
        <p className="px-2 text-center text-[12px] leading-[18px] text-ink-3">{m.chat_turn_notice()}</p>
      </div>
    </section>
  );
}
