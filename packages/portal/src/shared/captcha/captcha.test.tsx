import type { UnaryRequest } from '@connectrpc/connect';
import {
  MemohApiError,
  ProcessControlService,
  TenancyMode,
  WorkspacePairingService,
  createErrorTrackingInterceptor,
  type ErrorTracker,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalCaptchaProvider } from '#app/PortalCaptchaProvider';
import {
  CAPTCHA_CHALLENGE_REQUIRED_CODE,
  CAPTCHA_PROVIDER_UNAVAILABLE_CODE,
  isUserCanceledError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { createCaptchaInterceptor } from '#shared/api/transport';
import { setActiveLocale } from '#shared/i18n';
import {
  CAPTCHA_PROVIDER_HEADER,
  CAPTCHA_TOKEN_HEADER,
  CaptchaCanceledError,
  CaptchaExecutionError,
  CaptchaLoadError,
  createCaptchaRuntime,
  isCaptchaCanceledError,
  type CaptchaAdapter,
  type CaptchaAdapterRegistry,
  type CaptchaConfigView,
  type CaptchaExecuteOptions,
  type CaptchaProof,
  type CaptchaRuntime,
} from './index';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
}));

const MOCK_PRIMARY = 'mock_primary';
const MOCK_BACKUP = 'mock_backup';
const SEND_OTP_PROCEDURE = '/memoh.iam.v1.AuthService/SendEmailOTP';
const REGISTER_PROCEDURE = '/memoh.iam.v1.AuthService/RegisterWithPassword';

function makeSiteMeta(captcha?: CaptchaConfigView) {
  return {
    edition: 'oss',
    cellId: 'self-hosted',
    defaultLocale: 'en-US',
    supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
    capabilities: {
      openSignup: true,
      waitlistEnabled: false,
      allowTenantInviteSignup: false,
      authMethods: ['email_otp', 'password'],
      features: [],
      tenancyMode: TenancyMode.SINGLE,
      needsInitialSetup: false,
    },
    ...(captcha ? { captcha } : {}),
  };
}

function makeApiError(
  code: string,
  options?: {
    readonly kind?: 'dependency' | 'permission_denied' | 'failed_precondition';
    readonly status?: number;
    readonly metadata?: Readonly<Record<string, string>>;
  },
) {
  return new MemohApiError({
    code,
    kind: options?.kind ?? 'dependency',
    status: options?.status ?? 503,
    message: 'raw server error',
    retryable: false,
    retryAfterMs: null,
    requestId: 'req_captcha_1',
    traceId: null,
    fieldViolations: [],
    metadata: options?.metadata ?? {},
    cause: undefined,
  });
}

function makeUnaryRequest(
  serviceTypeName: string,
  methodName: string,
  options?: {
    readonly headers?: HeadersInit;
    readonly signal?: AbortSignal;
    readonly stream?: boolean;
  },
): UnaryRequest {
  return {
    stream: options?.stream ?? false,
    service: { typeName: serviceTypeName },
    method: { name: methodName },
    header: new Headers(options?.headers),
    signal: options?.signal ?? new AbortController().signal,
  } as unknown as UnaryRequest;
}

function renderHost(params: {
  readonly captcha?: CaptchaConfigView;
  readonly adapters?: CaptchaAdapterRegistry;
  readonly runtime?: CaptchaRuntime;
  readonly seedSiteMeta?: boolean;
}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  if (params.seedSiteMeta !== false) {
    qc.setQueryData(portalQueryKeys.siteMeta, makeSiteMeta(params.captcha));
  }
  const runtime = params.runtime ?? createCaptchaRuntime();
  const rendered = render(
    <QueryClientProvider client={qc}>
      <PortalCaptchaProvider adapters={params.adapters} runtime={runtime}>
        <div data-testid="app-content">App</div>
      </PortalCaptchaProvider>
    </QueryClientProvider>,
  );
  return { ...rendered, runtime, queryClient: qc };
}

describe('Neutral global captcha interceptor, FIFO queue, and silent-first dialog host', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    vi.restoreAllMocks();
    vi.resetAllMocks();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('acts as a zero-overhead passthrough with zero overlay DOM nodes when no adapters are registered', async () => {
    const { runtime } = renderHost({
      captcha: {
        providers: [{ provider: MOCK_PRIMARY, siteKey: 'k1' }],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {},
    });

    expect(screen.queryByTestId('captcha-challenge-dialog')).toBeNull();
    expect(screen.queryByTestId('captcha-challenge-container')).toBeNull();

    const seenHeaders: Array<{ readonly provider: string | null; readonly token: string | null }> = [];
    const next = vi.fn<(req: UnaryRequest) => Promise<string>>(async (req) => {
      seenHeaders.push({
        provider: req.header.get(CAPTCHA_PROVIDER_HEADER),
        token: req.header.get(CAPTCHA_TOKEN_HEADER),
      });
      return 'ok';
    });

    const invoke = createCaptchaInterceptor(runtime)(next as never);
    await expect(invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).resolves.toBe('ok');
    expect(seenHeaders).toEqual([{ provider: null, token: null }]);
  });

  it('proactively attaches captcha headers in 1 RTT on protectedProcedures hit and respects skip conditions', async () => {
    const resetSpy = vi.fn<() => void>();
    const executeSpy = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValue({ provider: MOCK_PRIMARY, token: 'proactive-tok-1' });

    const { runtime } = renderHost({
      captcha: {
        providers: [{ provider: MOCK_PRIMARY, siteKey: 'pk-1' }],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: {
          id: MOCK_PRIMARY,
          execute: executeSpy,
          reset: resetSpy,
        },
      },
    });

    const seen: Array<{ readonly provider: string | null; readonly token: string | null }> = [];
    const next = vi.fn<(req: UnaryRequest) => Promise<string>>(async (req) => {
      seen.push({
        provider: req.header.get(CAPTCHA_PROVIDER_HEADER),
        token: req.header.get(CAPTCHA_TOKEN_HEADER),
      });
      return 'sent';
    });

    const invoke = createCaptchaInterceptor(runtime)(next as never);
    await expect(invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).resolves.toBe('sent');

    expect(next).toHaveBeenCalledTimes(1);
    expect(executeSpy).toHaveBeenCalledWith(expect.objectContaining({ siteKey: 'pk-1', action: 'send_email_otp' }));
    expect(seen).toEqual([{ provider: MOCK_PRIMARY, token: 'proactive-tok-1' }]);
    expect(resetSpy).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('dialog')).toBeNull();

    // Skips GetSiteMeta, streaming requests, and requests that already supply X-Memoh-Captcha-Token.
    executeSpy.mockClear();
    await invoke(makeUnaryRequest('memoh.site.v1.SiteService', 'GetSiteMeta'));
    await invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP', { stream: true }));
    await invoke(
      makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP', {
        headers: { [CAPTCHA_TOKEN_HEADER]: 'explicit-caller-token' },
      }),
    );
    expect(executeSpy).not.toHaveBeenCalled();
  });

  const processWrites = ['SpawnProcess', 'SendInput', 'KillProcess'];

  it.each(processWrites)('never replays %s on a late challenge', async (method) => {
    const { runtime } = renderHost({
      seedSiteMeta: false,
      adapters: { [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: vi.fn<CaptchaAdapter['execute']>() } },
    });
    const challenge = makeApiError(CAPTCHA_CHALLENGE_REQUIRED_CODE, {
      kind: 'permission_denied',
      status: 403,
      metadata: { action: 'process' },
    });
    const next = vi.fn<() => Promise<never>>().mockRejectedValue(challenge);
    const invoke = createCaptchaInterceptor(runtime)(next);
    await expect(invoke(makeUnaryRequest(ProcessControlService.typeName, method))).rejects.toBe(challenge);
    expect(next).toHaveBeenCalledTimes(1);
    expect(mocks.getSiteMeta).not.toHaveBeenCalled();
  });

  it.each(processWrites)('proves %s before dispatch but never resends it with a backup provider', async (method) => {
    const primary = vi.fn<CaptchaAdapter['execute']>().mockResolvedValue({ provider: MOCK_PRIMARY, token: 'proof' });
    const backup = vi.fn<CaptchaAdapter['execute']>();
    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [`/${ProcessControlService.typeName}/${method}`]: 'process' },
      },
      adapters: {
        [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: primary },
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backup },
      },
    });
    const unavailable = makeApiError(CAPTCHA_PROVIDER_UNAVAILABLE_CODE);
    const next = vi.fn<() => Promise<never>>().mockRejectedValue(unavailable);
    const request = makeUnaryRequest(ProcessControlService.typeName, method);
    await expect(createCaptchaInterceptor(runtime)(next)(request)).rejects.toBe(unavailable);
    expect(primary).toHaveBeenCalledTimes(1);
    expect(request.header.get(CAPTCHA_TOKEN_HEADER)).toBe('proof');
    expect(next).toHaveBeenCalledTimes(1);
    expect(backup).not.toHaveBeenCalled();
    expect(mocks.getSiteMeta).not.toHaveBeenCalled();
  });

  it('never replays WorkspacePairingService.CreateConnectToken on late challenge or provider outage', async () => {
    const primary = vi.fn<CaptchaAdapter['execute']>().mockResolvedValue({ provider: MOCK_PRIMARY, token: 'proof' });
    const backup = vi.fn<CaptchaAdapter['execute']>();
    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [`/${WorkspacePairingService.typeName}/CreateConnectToken`]: 'pairing' },
      },
      adapters: {
        [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: primary },
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backup },
      },
    });
    const unavailable = makeApiError(CAPTCHA_PROVIDER_UNAVAILABLE_CODE);
    const nextUnavailable = vi.fn<() => Promise<never>>().mockRejectedValue(unavailable);
    const request = makeUnaryRequest(WorkspacePairingService.typeName, 'CreateConnectToken');
    await expect(createCaptchaInterceptor(runtime)(nextUnavailable)(request)).rejects.toBe(unavailable);
    expect(primary).toHaveBeenCalledTimes(1);
    expect(request.header.get(CAPTCHA_TOKEN_HEADER)).toBe('proof');
    expect(nextUnavailable).toHaveBeenCalledTimes(1);
    expect(backup).not.toHaveBeenCalled();

    const challenge = makeApiError(CAPTCHA_CHALLENGE_REQUIRED_CODE, {
      kind: 'permission_denied',
      status: 403,
      metadata: { action: 'pairing' },
    });
    const nextChallenge = vi.fn<() => Promise<never>>().mockRejectedValue(challenge);
    await expect(
      createCaptchaInterceptor(runtime)(nextChallenge)(
        makeUnaryRequest(WorkspacePairingService.typeName, 'CreateConnectToken'),
      ),
    ).rejects.toBe(challenge);
    expect(nextChallenge).toHaveBeenCalledTimes(1);
  });

  it('recovers from a cold cache on captcha.challenge_required by refreshing GetSiteMeta and replaying once', async () => {
    const executeSpy = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValue({ provider: MOCK_PRIMARY, token: 'cold-cache-tok' });
    const resetSpy = vi.fn<() => void>();

    mocks.getSiteMeta.mockResolvedValue(
      makeSiteMeta({
        providers: [{ provider: MOCK_PRIMARY, siteKey: 'cold-pk' }],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      }),
    );

    const { runtime } = renderHost({
      seedSiteMeta: false,
      adapters: {
        [MOCK_PRIMARY]: {
          id: MOCK_PRIMARY,
          execute: executeSpy,
          reset: resetSpy,
        },
      },
    });

    const challengeRequiredErr = makeApiError(CAPTCHA_CHALLENGE_REQUIRED_CODE, {
      kind: 'permission_denied',
      status: 403,
      metadata: { action: 'send_email_otp' },
    });

    const seenTokens: Array<string | null> = [];
    const next = vi
      .fn<(req: UnaryRequest) => Promise<string>>()
      .mockImplementationOnce(async (req) => {
        seenTokens.push(req.header.get(CAPTCHA_TOKEN_HEADER));
        throw challengeRequiredErr;
      })
      .mockImplementationOnce(async (req) => {
        seenTokens.push(req.header.get(CAPTCHA_TOKEN_HEADER));
        return 'replayed-ok';
      });

    const invoke = createCaptchaInterceptor(runtime)(next as never);
    await expect(invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).resolves.toBe('replayed-ok');

    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(executeSpy).toHaveBeenCalledWith(expect.objectContaining({ siteKey: 'cold-pk', action: 'send_email_otp' }));
    expect(seenTokens).toEqual([null, 'cold-cache-tok']);
    expect(resetSpy).toHaveBeenCalledTimes(1);
  });

  it('fails over on client error and on server captcha.provider_unavailable without looping or silent bypass', async () => {
    const primaryReset = vi.fn<() => void>();
    const backupReset = vi.fn<() => void>();
    const primaryExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValueOnce({ provider: MOCK_PRIMARY, token: 'primary-tok' })
      .mockRejectedValueOnce(new CaptchaLoadError(MOCK_PRIMARY, 'primary script blocked'));
    const backupExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValueOnce({ provider: MOCK_BACKUP, token: 'backup-server-failover-tok' })
      .mockResolvedValueOnce({ provider: MOCK_BACKUP, token: 'backup-client-failover-tok' })
      .mockRejectedValueOnce(new CaptchaExecutionError(MOCK_BACKUP, 'backup failed'));

    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: primaryExecute, reset: primaryReset },
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backupExecute, reset: backupReset },
      },
    });

    // 1. Server returns captcha.provider_unavailable -> switches to backup and replays once.
    const unavailableErr = makeApiError(CAPTCHA_PROVIDER_UNAVAILABLE_CODE, { kind: 'dependency', status: 503 });
    const seen1: Array<{ readonly provider: string | null; readonly token: string | null }> = [];
    const next1 = vi
      .fn<(req: UnaryRequest) => Promise<string>>()
      .mockImplementationOnce(async (req) => {
        seen1.push({
          provider: req.header.get(CAPTCHA_PROVIDER_HEADER),
          token: req.header.get(CAPTCHA_TOKEN_HEADER),
        });
        throw unavailableErr;
      })
      .mockImplementationOnce(async (req) => {
        seen1.push({
          provider: req.header.get(CAPTCHA_PROVIDER_HEADER),
          token: req.header.get(CAPTCHA_TOKEN_HEADER),
        });
        return 'backup-ok';
      });

    await expect(
      createCaptchaInterceptor(runtime)(next1 as never)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP')),
    ).resolves.toBe('backup-ok');
    expect(seen1).toEqual([
      { provider: MOCK_PRIMARY, token: 'primary-tok' },
      { provider: MOCK_BACKUP, token: 'backup-server-failover-tok' },
    ]);
    expect(primaryReset).toHaveBeenCalledTimes(1);
    expect(backupReset).toHaveBeenCalledTimes(1);

    // 2. Primary client-fails -> falls over to backup; if server ALSO returns unavailable, does NOT retry primary.
    const seen2: Array<string | null> = [];
    const next2 = vi.fn<(req: UnaryRequest) => Promise<string>>(async (req) => {
      seen2.push(req.header.get(CAPTCHA_PROVIDER_HEADER));
      throw unavailableErr;
    });
    await expect(
      createCaptchaInterceptor(runtime)(next2 as never)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP')),
    ).rejects.toBe(unavailableErr);
    expect(seen2).toEqual([MOCK_BACKUP]);

    // 3. All providers fail client-side -> throws error and NEVER calls next(req).
    primaryExecute.mockRejectedValueOnce(new CaptchaLoadError(MOCK_PRIMARY, 'blocked'));
    const nextNever = vi.fn<(req: UnaryRequest) => Promise<string>>();
    await expect(
      createCaptchaInterceptor(runtime)(nextNever as never)(
        makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'),
      ),
    ).rejects.toBeInstanceOf(CaptchaExecutionError);
    expect(nextNever).not.toHaveBeenCalled();
  });

  it('serializes concurrent protected RPCs through a FIFO queue with distinct tokens and per-request AbortSignal support', async () => {
    let activeCount = 0;
    let maxConcurrency = 0;
    const resolvers: Array<(proof: CaptchaProof) => void> = [];
    const seenActions: string[] = [];

    const adapter: CaptchaAdapter = {
      id: MOCK_PRIMARY,
      execute(opts) {
        activeCount += 1;
        maxConcurrency = Math.max(maxConcurrency, activeCount);
        seenActions.push(opts.action);
        return new Promise<CaptchaProof>((resolve, reject) => {
          opts.signal?.addEventListener(
            'abort',
            () => {
              activeCount -= 1;
              reject(new DOMException('aborted', 'AbortError'));
            },
            { once: true },
          );
          resolvers.push((proof) => {
            activeCount -= 1;
            resolve(proof);
          });
        });
      },
      reset: vi.fn<() => void>(),
    };

    const { runtime } = renderHost({
      captcha: {
        providers: [{ provider: MOCK_PRIMARY, siteKey: 'fifo-key' }],
        protectedProcedures: {
          [SEND_OTP_PROCEDURE]: 'send_email_otp',
          [REGISTER_PROCEDURE]: 'register_with_password',
        },
      },
      adapters: { [MOCK_PRIMARY]: adapter },
    });

    const dispatched: Array<{ readonly method: string; readonly token: string | null }> = [];
    const next = vi.fn<(req: UnaryRequest) => Promise<string>>(async (req) => {
      const token = req.header.get(CAPTCHA_TOKEN_HEADER);
      dispatched.push({ method: req.method.name, token });
      return `${req.method.name}:${token}`;
    });

    const invoke = createCaptchaInterceptor(runtime)(next as never);

    const abortedController = new AbortController();
    const p1 = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    const pAborted = invoke(
      makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP', { signal: abortedController.signal }),
    );
    const p2 = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'RegisterWithPassword'));

    // Only the first request should be executing while others wait in the FIFO queue.
    expect(activeCount).toBe(1);
    expect(seenActions).toEqual(['send_email_otp']);

    // Abort the middle queued request before it ever runs; it rejects immediately without touching p1 or p2.
    abortedController.abort();
    await expect(pAborted).rejects.toMatchObject({ name: 'AbortError' });

    // Settle p1 -> p2 should then start cleanly and receive its own distinct token.
    resolvers[0]?.({ provider: MOCK_PRIMARY, token: 'distinct-tok-1' });
    await expect(p1).resolves.toBe('SendEmailOTP:distinct-tok-1');

    expect(activeCount).toBe(1);
    expect(seenActions).toEqual(['send_email_otp', 'register_with_password']);
    resolvers[1]?.({ provider: MOCK_PRIMARY, token: 'distinct-tok-2' });
    await expect(p2).resolves.toBe('RegisterWithPassword:distinct-tok-2');

    expect(maxConcurrency).toBe(1);
    expect(dispatched).toEqual([
      { method: 'SendEmailOTP', token: 'distinct-tok-1' },
      { method: 'RegisterWithPassword', token: 'distinct-tok-2' },
    ]);
  });

  it('opens the dialog only on onInteractiveStart without reparenting the container and throws CaptchaCanceledError on user dismiss', async () => {
    let containerBeforeInteractive: HTMLElement | null = null;
    let triggerStart!: () => void;
    let triggerEnd!: () => void;
    let resolveInteractive!: (proof: CaptchaProof) => void;

    const resetSpy = vi.fn<() => void>();
    const backupExecute = vi.fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>();
    const interactiveAdapter: CaptchaAdapter = {
      id: MOCK_PRIMARY,
      execute(opts) {
        containerBeforeInteractive = opts.container ?? null;
        return new Promise<CaptchaProof>((resolve, reject) => {
          triggerStart = () => opts.onInteractiveStart?.();
          triggerEnd = () => opts.onInteractiveEnd?.();
          resolveInteractive = resolve;
          opts.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), {
            once: true,
          });
        });
      },
      reset: resetSpy,
    };

    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'int-key' },
          { provider: MOCK_BACKUP, siteKey: 'bak-key' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: interactiveAdapter,
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backupExecute },
      },
    });

    const next = vi.fn<(req: UnaryRequest) => Promise<string>>().mockResolvedValue('verified-ok');
    const invoke = createCaptchaInterceptor(runtime)(next as never);

    // 1. Interactive start -> visible dialog with the exact same container DOM node -> interactive end -> resolve.
    const pendingSuccess = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(containerBeforeInteractive).not.toBeNull();
    const viewport = document.querySelector<HTMLElement>('[data-slot="dialog-viewport"]');
    expect(viewport?.hasAttribute('inert')).toBe(true);

    act(() => {
      triggerStart();
    });
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(viewport?.hasAttribute('inert')).toBe(false);
    expect(screen.getByTestId('captcha-challenge-container')).toBe(containerBeforeInteractive);

    act(() => {
      triggerEnd();
      resolveInteractive({ provider: MOCK_PRIMARY, token: 'interactive-tok' });
    });
    await expect(pendingSuccess).resolves.toBe('verified-ok');
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(viewport?.hasAttribute('inert')).toBe(true);
    expect(resetSpy).toHaveBeenCalledTimes(1);

    // 2. User manually closes the interactive dialog -> CaptchaCanceledError (isUserCanceledError === true), NO backup failover.
    const pendingCancel = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    act(() => {
      triggerStart();
    });
    expect(screen.getByRole('dialog')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Close' }));

    let caughtError: unknown;
    try {
      await pendingCancel;
    } catch (error) {
      caughtError = error;
    }
    expect(caughtError).toBeInstanceOf(CaptchaCanceledError);
    expect(isCaptchaCanceledError(caughtError)).toBe(true);
    expect(isUserCanceledError(caughtError)).toBe(true);
    expect(backupExecute).not.toHaveBeenCalled();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(resetSpy).toHaveBeenCalledTimes(2);
  });

  it('preserves backup provider dismiss handler after primary client failure so user cancel does not deadlock the FIFO queue', async () => {
    let triggerBackupStart!: () => void;
    const primaryReset = vi.fn<() => void>();
    const backupReset = vi.fn<() => void>();
    let backupCall = 0;

    const primaryAdapter: CaptchaAdapter = {
      id: MOCK_PRIMARY,
      execute: vi
        .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
        .mockRejectedValue(new CaptchaLoadError(MOCK_PRIMARY, 'primary blocked')),
      reset: primaryReset,
    };
    const backupAdapter: CaptchaAdapter = {
      id: MOCK_BACKUP,
      execute(opts) {
        backupCall += 1;
        if (backupCall === 1) {
          return new Promise<CaptchaProof>((_resolve, reject) => {
            triggerBackupStart = () => opts.onInteractiveStart?.();
            opts.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), {
              once: true,
            });
          });
        }
        return Promise.resolve({ provider: MOCK_BACKUP, token: 'queued-backup-tok-2' });
      },
      reset: backupReset,
    };

    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: primaryAdapter,
        [MOCK_BACKUP]: backupAdapter,
      },
    });

    const seenTokens: Array<string | null> = [];
    const next = vi.fn<(req: UnaryRequest) => Promise<string>>(async (req) => {
      seenTokens.push(req.header.get(CAPTCHA_TOKEN_HEADER));
      return 'next-ok';
    });
    const invoke = createCaptchaInterceptor(runtime)(next as never);

    // Enqueue 2 requests: first fails primary -> opens backup interactive modal; second waits in FIFO queue.
    const firstReq = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    const secondReq = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));

    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });
    act(() => {
      triggerBackupStart();
    });
    expect(screen.getByRole('dialog')).toBeTruthy();

    // Closing the backup modal must abort immediately with CaptchaCanceledError and unblock the queued request.
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));

    await expect(firstReq).rejects.toBeInstanceOf(CaptchaCanceledError);
    await expect(secondReq).resolves.toBe('next-ok');
    expect(seenTokens).toEqual(['queued-backup-tok-2']);
    expect(primaryReset).toHaveBeenCalledTimes(2);
    expect(backupReset).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('refreshes SiteMeta health ordering in the background after captcha.provider_unavailable so subsequent requests target the healthy backup directly', async () => {
    const primaryExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValue({ provider: MOCK_PRIMARY, token: 'primary-tok' });
    const backupExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValue({ provider: MOCK_BACKUP, token: 'backup-tok' });

    mocks.getSiteMeta.mockResolvedValue(
      makeSiteMeta({
        providers: [
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      }),
    );

    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: primaryExecute },
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backupExecute },
      },
    });

    const unavailableErr = makeApiError(CAPTCHA_PROVIDER_UNAVAILABLE_CODE, { kind: 'dependency', status: 503 });
    const seenProviders: Array<string | null> = [];
    const next = vi
      .fn<(req: UnaryRequest) => Promise<string>>()
      .mockImplementationOnce(async (req) => {
        seenProviders.push(req.header.get(CAPTCHA_PROVIDER_HEADER));
        throw unavailableErr;
      })
      .mockImplementation(async (req) => {
        seenProviders.push(req.header.get(CAPTCHA_PROVIDER_HEADER));
        return 'ok';
      });

    const invoke = createCaptchaInterceptor(runtime)(next as never);
    await expect(invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).resolves.toBe('ok');

    // Flush background refreshSiteMeta promise chain.
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    await expect(invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).resolves.toBe('ok');

    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(seenProviders).toEqual([MOCK_PRIMARY, MOCK_BACKUP, MOCK_BACKUP]);
    expect(primaryExecute).toHaveBeenCalledTimes(1);
    expect(backupExecute).toHaveBeenCalledTimes(2);
  });

  it('rejects with CaptchaCanceledError or AbortError when an adapter ignores AbortSignal and resolves after dismissal or abort', async () => {
    let triggerStart!: () => void;
    let resolveLate!: (proof: CaptchaProof) => void;

    const ignoringAdapter: CaptchaAdapter = {
      id: MOCK_PRIMARY,
      execute(opts) {
        return new Promise<CaptchaProof>((resolve) => {
          triggerStart = () => opts.onInteractiveStart?.();
          resolveLate = resolve;
        });
      },
    };

    const { runtime } = renderHost({
      captcha: {
        providers: [{ provider: MOCK_PRIMARY, siteKey: 'pk-1' }],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: { [MOCK_PRIMARY]: ignoringAdapter },
    });

    const next = vi.fn<(req: UnaryRequest) => Promise<string>>().mockResolvedValue('should-not-send');
    const invoke = createCaptchaInterceptor(runtime)(next as never);

    // 1. User dismisses dialog while adapter ignores signal and resolves on the same tick.
    const req1 = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    act(() => {
      triggerStart();
    });
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    resolveLate({ provider: MOCK_PRIMARY, token: 'late-tok-1' });
    await expect(req1).rejects.toBeInstanceOf(CaptchaCanceledError);
    expect(next).not.toHaveBeenCalled();

    // 2. Request AbortSignal aborts while adapter ignores signal and resolves anyway.
    const abortCtrl = new AbortController();
    const req2 = invoke(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP', { signal: abortCtrl.signal }));
    abortCtrl.abort();
    resolveLate({ provider: MOCK_PRIMARY, token: 'late-tok-2' });
    await expect(req2).rejects.toMatchObject({ name: 'AbortError' });
    expect(next).not.toHaveBeenCalled();
  });

  it('pairs outer createErrorTrackingInterceptor with inner createCaptchaInterceptor without false 5xx alerts on failover or cancel', async () => {
    const captureException = vi.fn<ErrorTracker['captureException']>();
    const addBreadcrumb = vi.fn<ErrorTracker['addBreadcrumb']>();
    const tracker: ErrorTracker = {
      enabled: true,
      setPrincipal: vi.fn<ErrorTracker['setPrincipal']>(),
      addBreadcrumb,
      captureException,
      installGlobalHandlers: vi.fn<ErrorTracker['installGlobalHandlers']>(() => () => undefined),
      flush: vi.fn<ErrorTracker['flush']>().mockResolvedValue(true),
      close: vi.fn<ErrorTracker['close']>().mockResolvedValue(true),
    };

    let triggerStart!: () => void;
    const primaryExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValueOnce({ provider: MOCK_PRIMARY, token: 'tok-p1' })
      .mockResolvedValueOnce({ provider: MOCK_PRIMARY, token: 'tok-p2' })
      .mockImplementationOnce(
        (opts) =>
          new Promise<CaptchaProof>((_resolve, reject) => {
            triggerStart = () => opts.onInteractiveStart?.();
            opts.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), {
              once: true,
            });
          }),
      )
      .mockRejectedValueOnce(new CaptchaLoadError(MOCK_PRIMARY, 'blocked primary'));
    const backupExecute = vi
      .fn<(opts: CaptchaExecuteOptions) => Promise<CaptchaProof>>()
      .mockResolvedValueOnce({ provider: MOCK_BACKUP, token: 'tok-b1' })
      .mockResolvedValueOnce({ provider: MOCK_BACKUP, token: 'tok-b2' })
      .mockRejectedValueOnce(new CaptchaLoadError(MOCK_BACKUP, 'blocked backup'));

    const { runtime } = renderHost({
      captcha: {
        providers: [
          { provider: MOCK_PRIMARY, siteKey: 'pk-1' },
          { provider: MOCK_BACKUP, siteKey: 'pk-2' },
        ],
        protectedProcedures: { [SEND_OTP_PROCEDURE]: 'send_email_otp' },
      },
      adapters: {
        [MOCK_PRIMARY]: { id: MOCK_PRIMARY, execute: primaryExecute },
        [MOCK_BACKUP]: { id: MOCK_BACKUP, execute: backupExecute },
      },
    });

    const unavailableErr = makeApiError(CAPTCHA_PROVIDER_UNAVAILABLE_CODE, { kind: 'dependency', status: 503 });
    const wrapChain = (next: (req: UnaryRequest) => Promise<{ readonly stream: false; readonly header: Headers }>) =>
      createErrorTrackingInterceptor(tracker)(createCaptchaInterceptor(runtime)(next as never));

    // 1. Primary 503 recovers via backup -> 0 error-tracking captures.
    const nextRecover = vi
      .fn<(req: UnaryRequest) => Promise<{ readonly stream: false; readonly header: Headers }>>()
      .mockRejectedValueOnce(unavailableErr)
      .mockResolvedValueOnce({ stream: false, header: new Headers() });
    await expect(
      wrapChain(nextRecover)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP')),
    ).resolves.toBeTruthy();
    expect(captureException).toHaveBeenCalledTimes(0);

    // 2. Both providers return terminal 503 -> captured exactly once.
    const nextBothDown = vi
      .fn<(req: UnaryRequest) => Promise<{ readonly stream: false; readonly header: Headers }>>()
      .mockRejectedValue(unavailableErr);
    await expect(wrapChain(nextBothDown)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'))).rejects.toBe(
      unavailableErr,
    );
    expect(captureException).toHaveBeenCalledTimes(1);

    // 3. User dismisses interactive modal -> CaptchaCanceledError -> 0 additional captures.
    captureException.mockClear();
    const pendingCancel = wrapChain(nextRecover)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP'));
    act(() => {
      triggerStart();
    });
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await expect(pendingCancel).rejects.toBeInstanceOf(CaptchaCanceledError);
    expect(captureException).toHaveBeenCalledTimes(0);

    // 4. All providers fail client-side load -> captured once as warning captcha.client_load_failed (not 500 internal_error).
    captureException.mockClear();
    await expect(
      wrapChain(nextRecover)(makeUnaryRequest('memoh.iam.v1.AuthService', 'SendEmailOTP')),
    ).rejects.toBeInstanceOf(CaptchaLoadError);
    expect(captureException).toHaveBeenCalledTimes(1);
    expect(captureException).toHaveBeenCalledWith(
      expect.any(CaptchaLoadError),
      expect.objectContaining({
        level: 'warning',
        tags: expect.objectContaining({ 'apperr.code': 'captcha.client_load_failed' }),
      }),
    );
  });
});
