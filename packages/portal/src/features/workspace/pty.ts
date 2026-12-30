import {
  createClient,
  ExecutionService,
  isInvalidPageTokenError,
  MachineCredentialService,
  OperationOutcome,
  parseApiError,
  ProcessControlService,
  ProcessOutcomeKind,
  WorkspacePairingService,
  WorkspaceService,
  type Execution,
  type MemohApiError,
  type Process,
  type ProcessOutcome,
} from '@memoh/api-sdk';
import type { QueryFunctionContext } from '@tanstack/react-query';
import { portalTransport, TENANT_ID_HEADER } from '#shared/api/transport';
import { useTenantStore } from '#shared/session/tenantStore';

export const workspaceClient = createClient(WorkspaceService, portalTransport);
export const executionClient = createClient(ExecutionService, portalTransport);
export const processClient = createClient(ProcessControlService, portalTransport);
export const machineCredentialClient = createClient(MachineCredentialService, portalTransport);
export const pairingClient = createClient(WorkspacePairingService, portalTransport);

export const READ_CHUNK_BYTES = 65536;
export const EMPTY_BACKOFF_MS = [250, 500, 1000, 2000] as const;
export const ERROR_BACKOFF_MS = [500, 1000, 2000, 4000, 5000] as const;
const MAX_OUTPUT_CHARS = 1_048_576;

export type SessionIdentity = { tenantId: string; userId: string };
export type Attachment = { executionId: string; summary?: Execution };
export type InputIssue = 'failed' | 'unknown';
export type StartInput = {
  script: string;
  dir?: string;
  env?: Record<string, string>;
  displayName?: string;
};

export type View = {
  executionId: string;
  status: 'opening' | 'active' | 'paused' | 'invalid' | 'restarted' | 'uncertain' | 'startFailed' | 'ended';
  output: string;
  offset: bigint;
  eof: boolean;
  gap: boolean;
  canInput: boolean;
  sending: boolean;
  stopAttempted: boolean;
  inputIssue?: InputIssue;
  error?: unknown;
  outcome?: ProcessOutcome;
};

export function isCurrent(identity: SessionIdentity, state = useTenantStore.getState()) {
  return state.activeTenantId === identity.tenantId && state.activeTenantUserId === identity.userId;
}

export function options(identity: SessionIdentity, signal?: AbortSignal) {
  return { signal, headers: { [TENANT_ID_HEADER]: identity.tenantId }, timeoutMs: 15_000 };
}

export function isExecutionId(value: string) {
  return /^exec_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/.test(value) && value !== 'exec_00000000000000000000000000';
}

export function parseEnvText(raw: string): { env?: Record<string, string>; invalid: boolean } {
  if (!raw.trim()) return { invalid: false };
  const env: Record<string, string> = {};
  let count = 0;
  for (const line of raw.split(/\r?\n/)) {
    if (!line.trim()) continue;
    const eq = line.indexOf('=');
    if (eq <= 0) return { invalid: true };
    const key = line.slice(0, eq);
    const value = line.slice(eq + 1);
    if (
      !key ||
      key.trim() !== key ||
      /[\s=\p{Cc}\p{Cs}]/u.test(key) ||
      value.includes('\0') ||
      Object.hasOwn(env, key)
    ) {
      return { invalid: true };
    }
    env[key] = value;
    count += 1;
  }
  return count > 0 ? { env, invalid: false } : { invalid: false };
}

export function accessLost(api: MemohApiError) {
  return (
    api.kind === 'permission_denied' ||
    api.kind === 'unauthenticated' ||
    api.kind === 'not_found' ||
    ['workspace.access_revoked', 'workspace.disabled', 'workspace.not_found'].includes(api.code)
  );
}

// A cursor can expire when the caller's scope changes. Discard the page before a later error replaces this one.
export function rejectWorkspaceRead({ client, queryKey, signal }: QueryFunctionContext, error: unknown): never {
  if (!signal.aborted) {
    const api = parseApiError(error);
    if (accessLost(api) || isInvalidPageTokenError(api)) client.setQueryData(queryKey, null);
  }
  throw error;
}

export function confirmedOutcome(outcome?: ProcessOutcome) {
  switch (outcome?.kind) {
    case ProcessOutcomeKind.EXITED:
    case ProcessOutcomeKind.START_FAILED:
    case ProcessOutcomeKind.KILLED:
    case ProcessOutcomeKind.TIMEOUT:
    case ProcessOutcomeKind.DIED:
    case ProcessOutcomeKind.CANCELED:
    case ProcessOutcomeKind.SIGNALED:
      return outcome;
    default:
      return undefined;
  }
}

function startupFailureStatus(api: MemohApiError): View['status'] {
  if (accessLost(api)) return 'invalid';
  if (api.code === 'workspace.restarted') return 'restarted';
  if (['workspace.start_failed', 'workspace.offline', 'workspace.protocol_unsupported'].includes(api.code)) {
    return 'startFailed';
  }
  return 'uncertain';
}

function invalidSlice(requested: bigint, actual: bigint, next: bigint, byteLength: number) {
  return actual < 0n || actual < requested || next < actual || (byteLength > 0 && next === actual);
}

export class TerminalSession {
  private executionId = '';
  private status: View['status'] = 'opening';
  private output = '';
  private offset = 0n;
  private eof = false;
  private gap = false;
  private canInput = false;
  private sending = false;
  private stopAttempted = false;
  private inputIssue?: InputIssue;
  private error?: unknown;
  private outcome?: ProcessOutcome;
  private paused = false;
  private disposed = false;
  private decoder = new TextDecoder('utf-8');
  private controller?: AbortController;
  private timer?: ReturnType<typeof setTimeout>;
  private pendingWake?: () => void;
  private emptyReads = 0;
  private readErrors = 0;

  constructor(
    private readonly identity: SessionIdentity,
    private readonly workspaceId: string,
    private readonly show: (view: View) => void,
    private readonly onStarted?: (canInput: boolean) => void,
    private readonly onSessionError?: (error: unknown) => void,
  ) {}

  setPaused(paused: boolean) {
    this.paused = paused;
    if (paused) this.pause();
  }

  disconnect() {
    this.clearWait();
    this.controller?.abort();
    this.controller = undefined;
  }

  dispose() {
    this.disposed = true;
    this.disconnect();
    this.output = '';
    this.outcome = undefined;
    this.canInput = false;
  }

  private clearWait() {
    if (this.timer !== undefined) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.pendingWake = undefined;
  }

  private wakePull() {
    const wake = this.pendingWake;
    if (!wake) return;
    this.clearWait();
    wake();
  }

  private schedulePull(controller: AbortController, delayMs: number) {
    if (this.disposed || controller.signal.aborted || this.controller !== controller || this.eof) return;
    this.clearWait();
    const run = () => {
      this.clearWait();
      void this.pullNext(controller);
    };
    this.pendingWake = run;
    this.timer = setTimeout(run, delayMs);
  }

  private emit() {
    if (this.disposed || !isCurrent(this.identity)) return;
    this.show({
      executionId: this.executionId,
      status: this.status,
      output: this.output,
      offset: this.offset,
      eof: this.eof,
      gap: this.gap,
      canInput: this.canInput,
      sending: this.sending,
      stopAttempted: this.stopAttempted,
      inputIssue: this.inputIssue,
      error: this.error,
      outcome: this.outcome,
    });
  }

  private invalidate(error?: unknown) {
    this.output = '';
    this.outcome = undefined;
    this.canInput = false;
    this.sending = false;
    this.inputIssue = undefined;
    this.error = error;
    this.status = 'invalid';
    this.decoder = new TextDecoder('utf-8');
    this.emit();
    this.disconnect();
  }

  private pause(error?: unknown) {
    if (!this.controller || this.disposed) return;
    if (this.executionId) {
      this.status = 'paused';
      this.canInput = false;
      this.error = error;
    } else {
      this.status = 'uncertain';
      this.error = error;
    }
    this.emit();
    this.disconnect();
  }

  private matches(proc: Process) {
    return proc.workspaceId === this.workspaceId && proc.executionId === this.executionId && !proc.accessRevokedAt;
  }

  private openController() {
    const controller = new AbortController();
    const { signal } = controller;
    this.controller = controller;
    const onOffline = () => {
      if (this.executionId) this.pause();
      else {
        this.status = 'uncertain';
        this.emit();
        this.disconnect();
      }
    };
    const onPageHide = () => onOffline();
    window.addEventListener('offline', onOffline);
    window.addEventListener('pagehide', onPageHide);
    signal.addEventListener(
      'abort',
      () => {
        this.clearWait();
        if (this.controller === controller) this.controller = undefined;
        window.removeEventListener('offline', onOffline);
        window.removeEventListener('pagehide', onPageHide);
      },
      { once: true },
    );
    return controller;
  }

  async start(input: StartInput) {
    if (this.paused || this.disposed || this.controller || this.executionId || !isCurrent(this.identity)) return;
    const controller = this.openController();
    const { signal } = controller;
    const active = () => !this.disposed && !signal.aborted && isCurrent(this.identity);
    const call = options(this.identity, signal);
    let dispatched = false;
    this.status = 'opening';
    this.error = undefined;
    this.emit();
    try {
      if (!navigator.onLine) {
        this.status = 'startFailed';
        this.emit();
        this.disconnect();
        return;
      }
      dispatched = true;
      const result = await processClient.spawnProcess(
        {
          workspaceId: this.workspaceId,
          script: input.script,
          // This view renders one interactive terminal.
          tty: true,
          ...(input.dir ? { dir: input.dir } : {}),
          ...(input.env ? { env: input.env } : {}),
          ...(input.displayName ? { displayName: input.displayName } : {}),
        },
        call,
      );
      if (!active()) return;
      const proc = result.process;
      if (proc?.workspaceId !== this.workspaceId || !isExecutionId(proc.executionId)) {
        this.status = 'uncertain';
        this.emit();
        this.disconnect();
        return;
      }
      if (proc.accessRevokedAt) {
        this.invalidate();
        return;
      }
      this.executionId = proc.executionId;
      this.outcome = confirmedOutcome(proc.outcome);
      this.canInput = !this.outcome && !this.stopAttempted && proc.canInput;
      if (result.outcome !== OperationOutcome.OK) {
        this.status = 'uncertain';
        this.canInput = false;
        this.emit();
        this.disconnect();
        return;
      }
      if (this.outcome?.kind === ProcessOutcomeKind.START_FAILED) {
        this.status = 'ended';
        this.canInput = false;
        this.emit();
        this.disconnect();
        return;
      }
      this.status = 'active';
      this.onStarted?.(this.canInput);
      this.emit();
      this.emptyReads = 0;
      this.readErrors = 0;
      await this.pullNext(controller);
    } catch (error) {
      if (!active()) return;
      const api = parseApiError(error);
      if (!dispatched) {
        this.status = 'startFailed';
        this.emit();
        this.disconnect();
        return;
      }
      if (accessLost(api)) {
        this.invalidate(error);
        throw error;
      }
      const status = startupFailureStatus(api);
      this.status = status;
      this.canInput = false;
      this.error = status === 'startFailed' && api.code === 'workspace.start_failed' ? undefined : error;
      this.emit();
      this.disconnect();
      throw error;
    }
  }

  async attach(executionId: string) {
    if (this.paused || this.disposed || this.controller || !isCurrent(this.identity)) return;
    if (!isExecutionId(executionId)) return;
    if (this.executionId && this.executionId !== executionId) return;
    this.executionId ||= executionId;
    const controller = this.openController();
    const { signal } = controller;
    const active = () => !this.disposed && !signal.aborted && isCurrent(this.identity);
    const call = options(this.identity, signal);
    this.status = 'opening';
    this.error = undefined;
    this.emit();
    try {
      if (!navigator.onLine) {
        this.pause();
        return;
      }
      const { process: proc } = await processClient.getProcess(
        { workspaceId: this.workspaceId, executionId: this.executionId },
        call,
      );
      if (!active()) return;
      if (!proc || !this.matches(proc)) {
        this.invalidate();
        return;
      }
      this.outcome ??= confirmedOutcome(proc.outcome);
      this.canInput = !this.outcome && !this.stopAttempted && proc.canInput && this.inputIssue !== 'unknown';
      if (this.outcome?.kind === ProcessOutcomeKind.START_FAILED) {
        this.status = 'ended';
        this.canInput = false;
        this.emit();
        this.disconnect();
        return;
      }
      if (this.eof) {
        this.status = 'ended';
        this.canInput = false;
        this.emit();
        this.disconnect();
        return;
      }
      this.status = 'active';
      this.emit();
      this.emptyReads = 0;
      this.readErrors = 0;
      await this.pullNext(controller);
    } catch (error) {
      if (!active()) return;
      const api = parseApiError(error);
      if (accessLost(api)) {
        this.invalidate(error);
        throw error;
      }
      if (api.code === 'workspace.restarted') {
        this.status = 'restarted';
        this.canInput = false;
        this.error = error;
        this.emit();
        this.disconnect();
        throw error;
      }
      this.pause(error);
      throw error;
    }
  }

  private async pullNext(controller: AbortController) {
    const { signal } = controller;
    const active = () =>
      !this.disposed && !signal.aborted && isCurrent(this.identity) && this.controller === controller;
    if (!active() || this.eof) return;
    const requested = this.offset;
    try {
      const res = await processClient.readOutput(
        {
          workspaceId: this.workspaceId,
          executionId: this.executionId,
          byteOffset: requested,
          maxBytes: READ_CHUNK_BYTES,
        },
        options(this.identity, signal),
      );
      if (!active()) return;
      if (invalidSlice(requested, res.byteOffset, res.nextByteOffset, res.data.length)) {
        throw new Error('Invalid output slice offset');
      }
      this.readErrors = 0;
      this.error = undefined;
      if (res.byteOffset > requested) {
        this.gap = true;
        this.output = '';
        this.decoder = new TextDecoder('utf-8');
      }
      if (res.data.length > 0) {
        this.output += this.decoder.decode(res.data, { stream: true });
        if (this.output.length > MAX_OUTPUT_CHARS) {
          this.output = this.output.slice(this.output.length - MAX_OUTPUT_CHARS);
          this.gap = true;
        }
        this.emptyReads = 0;
      }
      this.offset = res.nextByteOffset;
      if (res.eof) {
        this.output += this.decoder.decode();
        this.eof = true;
        this.canInput = false;
        this.status = 'ended';
        this.emit();
        await this.refreshOutcomeAfterEOF(controller);
        return;
      }
      this.emit();
      if (res.data.length === 0) {
        const delay = EMPTY_BACKOFF_MS[Math.min(this.emptyReads, EMPTY_BACKOFF_MS.length - 1)];
        this.emptyReads += 1;
        this.schedulePull(controller, delay);
      } else {
        this.schedulePull(controller, 0);
      }
    } catch (error) {
      if (!active()) return;
      const api = parseApiError(error);
      if (accessLost(api)) {
        this.invalidate(error);
        this.onSessionError?.(error);
        return;
      }
      if (api.code === 'workspace.restarted') {
        this.status = 'restarted';
        this.canInput = false;
        this.error = error;
        this.emit();
        this.disconnect();
        return;
      }
      if (api.code === 'workspace.output_lost') {
        this.gap = true;
        this.pause(error);
        return;
      }
      if (!navigator.onLine) {
        this.pause();
        return;
      }
      this.error = error;
      this.readErrors += 1;
      if (this.readErrors >= ERROR_BACKOFF_MS.length) {
        this.pause(error);
        return;
      }
      const delay = ERROR_BACKOFF_MS[this.readErrors - 1];
      this.emit();
      this.schedulePull(controller, delay);
    }
  }

  private async refreshOutcomeAfterEOF(controller: AbortController) {
    const { signal } = controller;
    const active = () =>
      !this.disposed && !signal.aborted && isCurrent(this.identity) && this.controller === controller;
    try {
      const { process: last } = await processClient.getProcess(
        { workspaceId: this.workspaceId, executionId: this.executionId },
        options(this.identity, signal),
      );
      if (!active()) return;
      if (last && !this.matches(last)) {
        this.invalidate();
        return;
      }
      this.outcome ??= confirmedOutcome(last?.outcome);
      this.canInput = false;
      this.status = 'ended';
      this.error = undefined;
      this.emit();
    } catch (error) {
      if (!active()) return;
      const api = parseApiError(error);
      if (accessLost(api)) {
        this.invalidate(error);
        this.onSessionError?.(error);
        return;
      }
      this.error = error;
      this.emit();
    } finally {
      if (this.controller === controller) this.disconnect();
    }
  }

  async sendInput(text: string): Promise<boolean> {
    if (
      this.disposed ||
      this.paused ||
      !this.controller ||
      this.status !== 'active' ||
      !this.canInput ||
      this.sending ||
      this.stopAttempted ||
      this.outcome ||
      !text.length ||
      !isCurrent(this.identity)
    ) {
      return false;
    }
    const controller = this.controller;
    const { signal } = controller;
    const active = () =>
      !this.disposed && !signal.aborted && isCurrent(this.identity) && this.controller === controller;
    this.sending = true;
    this.inputIssue = undefined;
    this.emit();
    try {
      const data = new TextEncoder().encode(text);
      const result = await processClient.sendInput(
        { workspaceId: this.workspaceId, executionId: this.executionId, data },
        options(this.identity, signal),
      );
      if (!active()) return false;
      this.sending = false;
      if (result.outcome === OperationOutcome.OK) {
        this.emptyReads = 0;
        this.emit();
        this.wakePull();
        return true;
      }
      if (result.outcome === OperationOutcome.FAILED) {
        this.inputIssue = 'failed';
        this.emit();
        return false;
      }
      this.inputIssue = 'unknown';
      this.canInput = false;
      this.emit();
      return false;
    } catch (error) {
      if (!active()) return false;
      this.sending = false;
      const api = parseApiError(error);
      if (accessLost(api)) {
        this.invalidate(error);
        if (this.onSessionError) this.onSessionError(error);
        return false;
      }
      this.inputIssue = 'unknown';
      this.canInput = false;
      this.emit();
      return false;
    }
  }

  async stop() {
    if (
      this.disposed ||
      this.paused ||
      !this.controller ||
      !this.executionId ||
      this.stopAttempted ||
      this.outcome ||
      !['opening', 'active'].includes(this.status) ||
      !isCurrent(this.identity)
    ) {
      return;
    }
    const controller = this.controller;
    const { signal } = controller;
    const active = () =>
      !this.disposed && !signal.aborted && isCurrent(this.identity) && this.controller === controller;
    this.stopAttempted = true;
    this.canInput = false;
    this.emit();
    try {
      const { process: proc } = await processClient.killProcess(
        { workspaceId: this.workspaceId, executionId: this.executionId },
        options(this.identity, signal),
      );
      if (!active()) return;
      if (proc && !this.matches(proc)) {
        this.invalidate();
        return;
      }
      this.outcome ??= confirmedOutcome(proc?.outcome);
      this.emit();
      this.wakePull();
    } catch (error) {
      if (!active()) return;
      const api = parseApiError(error);
      if (accessLost(api)) {
        this.invalidate(error);
        this.onSessionError?.(error);
      }
      // Keep the view silent on lost stop replies without faking an exit.
    }
  }
}
