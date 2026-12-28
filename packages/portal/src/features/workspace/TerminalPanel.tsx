import { ExecutionPhase, ProcessOutcomeKind, type ProcessOutcome, type Workspace } from '@memoh/api-sdk';
import { AlertDialog, Button, Input, Textarea } from '@memoh/ui';
import { useMutation } from '@tanstack/react-query';
import { useLayoutEffect, useRef, useState } from 'react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { useTenantStore } from '#shared/session/tenantStore';
import { executionResult } from './ExecutionSummary';
import {
  isCurrent,
  isExecutionId,
  parseEnvText,
  TerminalSession,
  type Attachment,
  type SessionIdentity,
  type View,
} from './pty';

function describe(view: View, m: PortalMessages) {
  switch (view.status) {
    case 'opening':
      return m.workspace_opening();
    case 'active':
      return m.workspace_running();
    case 'paused':
      return view.inputIssue ? null : m.workspace_paused();
    case 'invalid':
    case 'restarted':
      return m.workspace_invalid();
    case 'uncertain':
      return m.workspace_uncertain();
    case 'startFailed':
      return m.workspace_start_failed();
    case 'ended':
      return view.outcome ? null : m.workspace_result_unknown();
  }
}

function describeOutcome(result: ProcessOutcome, m: PortalMessages) {
  if (result.kind === ProcessOutcomeKind.START_FAILED) return m.workspace_start_failed();
  return result.exitCode === undefined ? m.workspace_ended() : m.workspace_exit({ code: String(result.exitCode) });
}

type TerminalPanelProps = {
  identity: SessionIdentity;
  workspace: Workspace;
  attachment?: Attachment;
  paused: boolean;
  onReview: (executionId: string) => void;
  onScreenChange?: (identity: SessionIdentity | null) => void;
};

export function TerminalPanel({
  identity: { tenantId, userId },
  workspace,
  attachment,
  paused,
  onReview,
  onScreenChange,
}: TerminalPanelProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const sessionRef = useRef<TerminalSession | null>(null);
  const outputRef = useRef<HTMLPreElement>(null);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const pendingFocus = useRef<'input' | 'output' | null>(null);
  const [script, setScript] = useState('');
  const [dir, setDir] = useState('');
  const [envText, setEnvText] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [enteredId, setEnteredId] = useState('');
  const [stdinText, setStdinText] = useState('');
  const [confirmStop, setConfirmStop] = useState(false);
  const [view, setView] = useState<View>();

  const invalidName = Array.from(displayName).length > 120 || /[\p{Cc}\p{Cs}\u2028\u2029]/u.test(displayName);
  const envParsed = parseEnvText(envText);
  const executionId = enteredId.trim();
  const validId = isExecutionId(executionId);
  const discard = view?.status === 'invalid' || view?.status === 'restarted';
  const known =
    view && view.status !== 'invalid' && attachment?.summary?.phase === ExecutionPhase.FINISHED
      ? attachment.summary
      : undefined;
  const formDisabled = paused || Boolean(enteredId);
  const canStart = !formDisabled && !invalidName && !envParsed.invalid && Boolean(script.trim());
  const canResume = !paused && validId;
  const inputEnabled = Boolean(
    view && view.status === 'active' && view.canInput && !paused && !view.outcome && !view.stopAttempted,
  );
  const canStop = Boolean(
    view?.executionId && !paused && !view.outcome && !view.stopAttempted && ['opening', 'active'].includes(view.status),
  );

  const sessionError = useMutation({
    mutationFn: async (error: unknown) => {
      throw error;
    },
    retry: false,
    networkMode: 'always',
  });
  const reportSessionError = sessionError.mutate;

  useLayoutEffect(() => {
    const identity = { tenantId, userId };
    const session = new TerminalSession(
      identity,
      workspace.id,
      setView,
      (canInput) => {
        pendingFocus.current = canInput ? 'input' : 'output';
      },
      (error) => reportSessionError(error),
    );
    sessionRef.current = session;
    const unsubscribe = useTenantStore.subscribe(() => {
      if (!isCurrent(identity)) session.disconnect();
    });
    onScreenChange?.(identity);
    if (attachment) void session.attach(attachment.executionId).catch(reportSessionError);
    return () => {
      onScreenChange?.(null);
      unsubscribe();
      sessionRef.current = null;
      session.dispose();
    };
  }, [tenantId, userId, workspace.id, attachment, onScreenChange, reportSessionError]);

  useLayoutEffect(() => {
    sessionRef.current?.setPaused(paused);
  }, [paused]);

  useLayoutEffect(() => {
    const target = pendingFocus.current;
    if (!target || view?.status !== 'active') return;
    pendingFocus.current = null;
    if (target === 'input' && inputRef.current) inputRef.current.focus();
    else outputRef.current?.focus();
  }, [view?.status]);

  useLayoutEffect(() => {
    const node = outputRef.current;
    if (!node || !view?.output) return;
    node.scrollTop = node.scrollHeight;
  }, [view?.output]);

  const startScript = () => {
    if (!canStart) return;
    void sessionRef.current
      ?.start({
        script,
        ...(dir.trim() ? { dir: dir.trim() } : {}),
        ...(envParsed.env ? { env: envParsed.env } : {}),
        ...(displayName.trim() ? { displayName: displayName.trim() } : {}),
      })
      .catch(reportSessionError);
  };

  const sendInput = async () => {
    if (!inputEnabled || !stdinText.length) return;
    const ok = await sessionRef.current?.sendInput(stdinText);
    if (ok) setStdinText('');
  };

  return (
    <section data-sentry-block="" className="flex min-h-0 flex-1 flex-col gap-3">
      {view?.status !== 'invalid' && <h2 className="truncate font-medium">{workspace.name}</h2>}
      {!view && attachment ? (
        <p>{m.workspace_opening()}</p>
      ) : !view ? (
        <>
          <p className="text-sm text-ink-2">{m.workspace_hint()}</p>
          <div className="space-y-3 text-sm">
            <div className="space-y-1">
              <label htmlFor="workspace-script">{m.workspace_script()}</label>
              <Textarea
                id="workspace-script"
                className="font-mono text-[13px]"
                rows={4}
                spellCheck={false}
                autoComplete="off"
                disabled={formDisabled}
                value={script}
                onChange={(event) => setScript(event.target.value)}
              />
            </div>
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <label htmlFor="workspace-dir">{m.workspace_dir()}</label>
                <Input
                  id="workspace-dir"
                  className="font-mono text-[13px]"
                  autoComplete="off"
                  spellCheck={false}
                  disabled={formDisabled}
                  value={dir}
                  onChange={(event) => setDir(event.target.value)}
                />
              </div>
              <div className="space-y-1">
                <label htmlFor="workspace-display-name">{m.workspace_display_name()}</label>
                <Input
                  id="workspace-display-name"
                  aria-describedby="workspace-name-help"
                  aria-invalid={invalidName}
                  value={displayName}
                  disabled={formDisabled}
                  autoComplete="off"
                  onChange={(event) => setDisplayName(event.target.value)}
                />
                <p id="workspace-name-help" className="text-xs text-ink-2">
                  {m.workspace_name_help()}
                </p>
                {invalidName && (
                  <p role="alert" className="text-danger">
                    {m.workspace_name_invalid()}
                  </p>
                )}
              </div>
            </div>
            <div className="space-y-1">
              <label htmlFor="workspace-env">{m.workspace_env()}</label>
              <Textarea
                id="workspace-env"
                className="min-h-[64px] font-mono text-[13px]"
                rows={2}
                placeholder="KEY=VALUE"
                spellCheck={false}
                autoComplete="off"
                aria-invalid={envParsed.invalid}
                disabled={formDisabled}
                value={envText}
                onChange={(event) => setEnvText(event.target.value)}
              />
              {envParsed.invalid && (
                <p role="alert" className="text-danger">
                  {m.workspace_env_invalid()}
                </p>
              )}
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <Button variant="primary" disabled={!canStart} onClick={startScript}>
              {m.workspace_start()}
            </Button>
            <Input
              aria-label={m.workspace_execution_id()}
              aria-invalid={Boolean(enteredId) && !validId}
              placeholder={m.workspace_execution_id()}
              autoComplete="off"
              disabled={paused}
              spellCheck={false}
              className="min-w-40 flex-1 font-mono text-[13px]"
              value={enteredId}
              onChange={(event) => setEnteredId(event.target.value)}
            />
            <Button
              disabled={!canResume}
              onClick={() => void sessionRef.current?.attach(executionId).catch(reportSessionError)}
            >
              {m.workspace_resume()}
            </Button>
          </div>
        </>
      ) : (
        <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
          <div className="min-w-0">
            {view.executionId && !(view.status === 'invalid' && (attachment || view.error != null)) && (
              <p className="break-all">
                {m.workspace_execution_id()}: <code className="select-all">{view.executionId}</code>
              </p>
            )}
            <output className="block text-ink-2">
              {view.outcome && <span className="block">{describeOutcome(view.outcome, m)}</span>}
              {!view.outcome && known && <span className="block">{executionResult(known, m)}</span>}
              {view.outcome?.outputMayBeIncomplete && <span className="block">{m.workspace_incomplete()}</span>}
              {!(known && view.status === 'ended') && describe(view, m)}
              {view.gap && <span className="block text-ink">{m.workspace_gap()}</span>}
              {view.inputIssue && (
                <span className="block text-danger">
                  {view.inputIssue === 'unknown' ? m.workspace_input_unknown() : m.workspace_input_failed()}
                </span>
              )}
            </output>
            {view.error != null && (
              <p role="alert" className="text-danger">
                {formatError(view.error)}
              </p>
            )}
          </div>
          <div className="flex flex-wrap gap-2">
            {view.status === 'invalid' && view.executionId && (
              <Button disabled={paused} onClick={() => onReview(view.executionId)}>
                {m.workspace_details()}
              </Button>
            )}
            {view.executionId && ['paused', 'uncertain'].includes(view.status) && (
              <Button
                disabled={paused}
                onClick={() => void sessionRef.current?.attach(view.executionId).catch(reportSessionError)}
              >
                {m.workspace_reconnect()}
              </Button>
            )}
            {canStop && (
              <Button variant="danger" onClick={() => setConfirmStop(true)}>
                {m.workspace_stop()}
              </Button>
            )}
          </div>
        </div>
      )}
      {!discard && view && (
        <pre
          ref={outputRef}
          role="log"
          tabIndex={-1}
          data-terminal-output=""
          className="min-h-48 flex-1 overflow-auto rounded-[var(--radius-control)] bg-black p-3 font-mono text-[13px] leading-relaxed whitespace-pre-wrap break-words text-zinc-100 select-text"
        >
          {view.output}
        </pre>
      )}
      {!discard && inputEnabled && (
        <form
          className="flex flex-col gap-2 sm:flex-row sm:items-end"
          onSubmit={(event) => {
            event.preventDefault();
            void sendInput();
          }}
        >
          <div className="min-w-0 flex-1 space-y-1 text-sm">
            <label htmlFor="workspace-input">{m.workspace_input()}</label>
            <Textarea
              ref={inputRef}
              id="workspace-input"
              className="min-h-[44px] font-mono text-[13px]"
              rows={2}
              spellCheck={false}
              autoComplete="off"
              disabled={view?.sending}
              value={stdinText}
              onChange={(event) => setStdinText(event.target.value)}
            />
          </div>
          <Button type="submit" variant="primary" loading={view?.sending} disabled={!stdinText.length || view?.sending}>
            {m.workspace_send()}
          </Button>
        </form>
      )}
      {!discard && view && <p className="text-xs text-ink-3">{m.workspace_leave()}</p>}
      <AlertDialog
        open={confirmStop && canStop}
        onOpenChange={setConfirmStop}
        title={m.workspace_stop_title()}
        description={m.workspace_stop_description()}
        detail={<code data-sentry-block="">{view?.executionId}</code>}
        confirmLabel={m.workspace_confirm_stop()}
        cancelLabel={m.common_cancel()}
        onConfirm={() => {
          if (!confirmStop || !canStop) return;
          setConfirmStop(false);
          void sessionRef.current?.stop();
        }}
      />
    </section>
  );
}
