import { isApiErrorCode } from '@memoh/api-sdk';
import { Button, IconButton, Textarea, cn, composerSurfaceClass } from '@memoh/ui';
import { useNavigate } from '@tanstack/react-router';
import { ArrowUp, Plus, Settings2, Square, X } from 'lucide-react';
import { useEffectEvent, useLayoutEffect, useState, type ContextType } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { TURN_QUEUE_FULL_CODE } from '#shared/api/errors';
import { ossPortalHref } from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { ControlReceipts } from './ChatControls';
import type { ChatSessions } from './ChatSessions';
import { ChatTranscript } from './ChatTranscript';
import { useChatWorkspace } from './ChatWorkspace';
import { ModelStatus, TargetPicker, queryError } from './ModelPicker';
import { initializationFailed } from './chatHistory';
import { useChatTurn, type SubmissionResult } from './chatTurn';
import { modelChange, useChatProviders, useHttpModel, type ModelSelection } from './providerApi';

export function ChatPage({ chats }: { chats: NonNullable<ContextType<typeof ChatSessions>> }) {
  const { session, select, drafts, selection, editDraft, onFirstSend } = chats;
  const m = useMessages();
  const { formatError, formatErrorCode } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const providers = useChatProviders();
  const turn = useChatTurn(session, drafts, onFirstSend, chats.directory.byId.get(session.conversationId));
  const { history, older, live, draft, missing } = turn;
  const awaitingDispatch = turn.controlError === 'dispatch';
  const receipts = awaitingDispatch ? turn.receipts.filter((receipt) => receipt.result) : turn.receipts;
  const saved = missing ? null : history.data;
  const fixed = saved?.providerId ? saved : (live?.target ?? saved);
  const startFailed = initializationFailed(saved);
  const restoring = session.resume && !fixed && !missing;
  const target = useHttpModel(
    providers,
    restoring || startFailed ? undefined : (fixed ?? selection),
    fixed ? 'bound' : 'chat',
    turn.thinkingBudgetTokens,
  );
  const needsProvider =
    !startFailed &&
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
  const workspace = useChatWorkspace(session, !fixed && !session.resume);
  const canSend =
    (!session.resume || !!saved?.turnClock) && target.valid && workspace.ready && !turn.busy && !!draft.trim();
  const pickerDisabled = turn.busy || !!live || !!saved?.turnOpen || turn.waitingTurn;
  // Discard an open submenu or manual entry if its original target has changed.
  const pickerKey = saved
    ? [saved.turnClock, saved.providerId, saved.model, saved.reasoningEffort, saved.serviceTier].join(':')
    : fixed
      ? 'live'
      : 'draft';

  const [manualRejection, setManualRejection] = useState<string>();
  const refresh = () => void turn.refresh();
  const historyBusy = history.fetchStatus !== 'idle';
  const historyError = (retry: () => void) =>
    history.isError &&
    fixed && <InlineRefreshErrorBanner error={history.error} onRetry={retry} retrying={historyBusy} />;

  function draftAlert() {
    if (turn.turnError == null) return m.chat_turn_interrupted();
    const message = formatError(turn.turnError);
    return isApiErrorCode(turn.turnError, TURN_QUEUE_FULL_CODE) ? message : `${m.chat_turn_interrupted()} ${message}`;
  }

  async function chooseModel(next: ModelSelection): Promise<SubmissionResult | { status: 'local' }> {
    if (pickerDisabled) return { status: 'notSent', reason: 'unavailable' };
    if (!fixed) {
      editDraft(next);
      return { status: 'local' };
    }
    const change = modelChange(target, next);
    if (change) return turn.submitControl({ case: 'config', value: { ...change, resume: false } });
    if (turn.controlErrorId) turn.dismissControlError();
    return { status: 'local' };
  }

  // Text can precede the missing head (typing during submission) or follow it
  // (editing or restoring). Promote the same editable draft in either order.
  const promoteDraft = useEffectEvent(editDraft);
  useLayoutEffect(() => {
    if (missing && draft.trim()) promoteDraft();
  }, [missing, draft]);

  function setDraft(text: string) {
    turn.setDraft(text);
    if (!session.resume) editDraft();
  }

  function submit() {
    if (!canSend || !target.canSubmit() || !workspace.canSubmit()) return;
    void turn.send(
      {
        providerId: target.providerId,
        model: fixed ? target.model : target.model.trim(),
        ...(fixed ? {} : { reasoningEffort: selection?.reasoningEffort, serviceTier: selection?.serviceTier }),
      },
      workspace.binding,
    );
  }

  let status: string | undefined;
  const phase = saved?.phase || live?.phase;
  if (turn.stopping) status = m.chat_turn_stopping();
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
        <h1 className="truncate text-[16px] font-medium tracking-[-0.02em]">{m.chat_nav_label()}</h1>
        <Button size="sm" variant="secondary" onClick={() => select()}>
          <Plus size={15} aria-hidden="true" />
          {m.chat_turn_new()}
        </Button>
      </header>
      <ChatTranscript
        session={session}
        revertClock={saved?.revertClock ?? 0n}
        items={turn.items}
        status={status}
        onOlder={turn.onOlder}
        loadingOlder={older.fetchStatus !== 'idle'}
      >
        {history.isError && !fixed ? (
          <QueryErrorState compact error={history.error} onRetry={refresh} retrying={history.isFetching} />
        ) : !fixed && !restoring && providers.isError && !providers.data ? (
          queryError(providers, true)
        ) : !fixed && !status ? (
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
        {!!saved?.pending.length && (
          <output className="px-2 text-[13px] text-ink-2">
            {m.chat_control_pending({ count: saved.pending.length })}
          </output>
        )}
        {turn.observation.isError && !history.isError && (
          <InlineRefreshErrorBanner
            error={turn.observation.error}
            onRetry={() => void turn.observation.refetch()}
            retrying={turn.observation.isFetching}
          />
        )}
        {turn.errorCode && !startFailed && (
          <p role="alert" className="px-2 text-[13px] text-danger">
            {formatErrorCode(turn.errorCode, m.chat_control_failed())}
          </p>
        )}
        {!!receipts.length && <ControlReceipts turn={{ ...turn, receipts }} />}
        {(turn.unconfirmed || turn.unknownTurn) && !history.isError && (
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
        {turn.controlError && (!manualRejection || manualRejection !== turn.controlErrorId) && (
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
        {turn.stopError && (
          <p role="alert" className="px-2 text-[13px] text-danger">
            {formatError(turn.stopError)}
          </p>
        )}
        {historyError(refresh)}
        {!history.isError && live?.phase === 'retained' && (
          <div role="alert" className="flex items-center gap-2 px-2 text-[13px] text-danger">
            {m.chat_turn_interrupted()}
            <Button size="xs" onClick={refresh}>
              {m.common_retry()}
            </Button>
          </div>
        )}
        {older.isError && !history.isError && (
          <InlineRefreshErrorBanner error={older.error} onRetry={turn.onOlder} retrying={older.isFetching} />
        )}
        {turn.recoverable && !history.isError && !startFailed && (
          <p role="alert" className="px-2 text-[13px] leading-5 text-danger">
            {draftAlert()}
          </p>
        )}
        {turn.recoverable && (
          <details className="px-2 text-[13px] text-ink-2">
            <summary className="cursor-pointer">{m.chat_turn_previous()}</summary>
            <p className="max-h-28 overflow-y-auto whitespace-pre-wrap [overflow-wrap:anywhere]">{turn.recoverable}</p>
            {!startFailed && !restoring && (
              <Button size="xs" disabled={!!draft || turn.busy} onClick={turn.restore}>
                {m.chat_turn_restore()}
              </Button>
            )}
          </details>
        )}
        {(!providers.isError || fixed || providers.data) && <ModelStatus target={target} bound={!!fixed} />}
        {fixed && needsProvider && manageProviders}
        {(fixed || selection || target.providerOptions.length > 0) && !restoring && !startFailed && (
          <form
            className={cn(composerSurfaceClass(), 'flex flex-col gap-2 p-2 focus-within:border-control-border-focus')}
            onSubmit={(event) => {
              event.preventDefault();
              submit();
            }}
          >
            <Textarea
              variant="composer"
              autoResize
              rows={1}
              value={draft}
              onChange={(event) => setDraft(event.target.value)}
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
            <div className="flex min-w-0 items-center justify-between gap-2">
              <TargetPicker
                key={pickerKey}
                target={target}
                disabled={pickerDisabled}
                onChange={chooseModel}
                onRejection={setManualRejection}
                onDismiss={(id) => {
                  if (id === turn.controlErrorId) turn.dismissControlError();
                }}
                historyError={historyError(() => void turn.reload())}
              />
              <div className="flex shrink-0 items-center gap-1">
                {turn.stop && (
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
