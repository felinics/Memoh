import { ExecutionExitKind, ExecutionPhase, ExecutionTerminationReason, type Execution } from '@memoh/api-sdk';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';

function phaseLabel(phase: ExecutionPhase, m: PortalMessages) {
  switch (phase) {
    case ExecutionPhase.REGISTERED:
      return m.workspace_registered();
    case ExecutionPhase.START_UNCONFIRMED:
      return m.workspace_unconfirmed();
    case ExecutionPhase.RUNNING:
      return m.workspace_started();
    case ExecutionPhase.FINISHED:
      return m.workspace_finished();
    default:
      return m.workspace_outcome_unknown();
  }
}

export function executionResult(item: Execution, m: PortalMessages) {
  if (item.phase !== ExecutionPhase.FINISHED) return phaseLabel(item.phase, m);
  const facts: string[] = [];
  switch (item.terminationReason) {
    case ExecutionTerminationReason.START_FAILED:
      facts.push(m.workspace_launch_failed());
      break;
    case ExecutionTerminationReason.CANCELED:
      facts.push(m.workspace_canceled());
      break;
    case ExecutionTerminationReason.TIMEOUT:
      facts.push(m.workspace_timed_out());
      break;
    case ExecutionTerminationReason.KILL:
      facts.push(m.workspace_stopped());
      break;
  }
  if (item.exitCode !== undefined) facts.push(m.workspace_exit({ code: String(item.exitCode) }));
  if (item.signal) facts.push(m.workspace_signal({ signal: item.signal }));
  if (facts.length) return facts.join(' ');
  if (item.exitKind === ExecutionExitKind.NOT_STARTED) return m.workspace_not_started();
  if (item.exitKind === ExecutionExitKind.DIED) return m.workspace_died();
  if (item.exitKind === ExecutionExitKind.SIGNAL) return m.workspace_signaled();
  return m.workspace_finished();
}

export function ExecutionSummary({ item, detail }: { item: Execution; detail?: boolean }) {
  const m = useMessages();
  const { locale } = useLocale();
  return (
    <div className="min-w-0 space-y-1 text-sm">
      {item.displayName && (
        <p className="font-medium break-words" dir="auto">
          {item.displayName}
        </p>
      )}
      <code className="block text-xs break-all text-ink-2 select-all">{item.executionId}</code>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <span>{executionResult(item, m)}</span>
        {item.accessRevoked && <span className="text-ink-2">{m.workspace_revoked()}</span>}
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-ink-2">
        <span>
          {m.workspace_created()}: {formatDateTime(item.createdAt, locale)}
        </span>
        {detail && item.finishedAt && (
          <span>
            {m.workspace_finished()}: {formatDateTime(item.finishedAt, locale)}
          </span>
        )}
        {detail && item.initiatorId && (
          <span className="break-all">
            {m.workspace_initiator()}: {item.initiatorId}
          </span>
        )}
      </div>
    </div>
  );
}
