import type * as ApiSdk from '@memoh/api-sdk';
import type {
  AttachReplayIntegrationOptions,
  ErrorTracker,
  ErrorTrackerOptions,
  ErrorTrackingRuntimeModule,
  ErrorTrackingSource,
  LazyErrorTrackerOptions,
} from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const mocks = {
  loadRuntimeCalled: vi.fn<() => void>(),
  loadReplayCalled: vi.fn<() => void>(),
  replayModuleLoaded: vi.fn<() => void>(),
  initErrorTracker:
    vi.fn<(source: ErrorTrackingSource | null | undefined, options?: ErrorTrackerOptions) => ErrorTracker>(),
  attachReplayIntegration: vi.fn<(options?: AttachReplayIntegrationOptions) => boolean>(),
  trackerClose: vi.fn<() => Promise<boolean>>(),
  trackerInstallGlobalHandlers: vi.fn<() => () => void>(),
  trackerUninstallGlobalHandlers: vi.fn<() => void>(),
};

function createActiveMockTracker(): ErrorTracker {
  return {
    enabled: true,
    setPrincipal: vi.fn<ErrorTracker['setPrincipal']>(),
    addBreadcrumb: vi.fn<ErrorTracker['addBreadcrumb']>(),
    captureException: vi.fn<ErrorTracker['captureException']>(() => 'evt_1'),
    installGlobalHandlers: mocks.trackerInstallGlobalHandlers,
    flush: vi.fn<ErrorTracker['flush']>(async () => true),
    close: mocks.trackerClose,
  };
}

describe('portal errorTracking lazy runtime and opt-in replay', () => {
  let teardownCurrent: (() => void) | null = null;

  beforeEach(() => {
    vi.resetModules();
    vi.clearAllMocks();
    teardownCurrent = null;
    mocks.trackerClose.mockResolvedValue(true);
    mocks.trackerInstallGlobalHandlers.mockReturnValue(mocks.trackerUninstallGlobalHandlers);
    mocks.initErrorTracker.mockImplementation(() => createActiveMockTracker());
    mocks.attachReplayIntegration.mockReturnValue(true);

    vi.doMock('@memoh/api-sdk/error-tracking', () => ({
      initErrorTracker: mocks.initErrorTracker,
    }));

    vi.doMock('@memoh/api-sdk/error-tracking-replay', () => {
      mocks.replayModuleLoaded();
      return {
        attachReplayIntegration: mocks.attachReplayIntegration,
      };
    });

    vi.doMock('@memoh/api-sdk', async () => {
      const actual = await vi.importActual<typeof ApiSdk>('@memoh/api-sdk');
      return {
        ...actual,
        createLazyErrorTracker(
          loadRuntime: () => Promise<ErrorTrackingRuntimeModule>,
          defaultOptions?: LazyErrorTrackerOptions,
        ) {
          const originalLoadReplay = defaultOptions?.loadReplay;
          return actual.createLazyErrorTracker(
            () => {
              mocks.loadRuntimeCalled();
              return loadRuntime();
            },
            {
              ...defaultOptions,
              ...(originalLoadReplay
                ? {
                    loadReplay: () => {
                      mocks.loadReplayCalled();
                      return originalLoadReplay();
                    },
                  }
                : {}),
            },
          );
        },
      };
    });
  });

  afterEach(() => {
    teardownCurrent?.();
    vi.doUnmock('@memoh/api-sdk');
    vi.doUnmock('@memoh/api-sdk/error-tracking');
    vi.doUnmock('@memoh/api-sdk/error-tracking-replay');
  });

  it('stays Noop and loads neither core runtime nor replay when DSN is empty or absent', async () => {
    const { initErrorTracking, portalErrorTracker, teardownErrorTracking } = await import('./errorTracking');
    teardownCurrent = teardownErrorTracking;

    await initErrorTracking({ edition: 'oss', errorTracking: { dsn: '' } });

    expect(portalErrorTracker.enabled).toBe(false);
    expect(mocks.loadRuntimeCalled).not.toHaveBeenCalled();
    expect(mocks.loadReplayCalled).not.toHaveBeenCalled();
    expect(mocks.replayModuleLoaded).not.toHaveBeenCalled();
    expect(mocks.initErrorTracker).not.toHaveBeenCalled();
    expect(mocks.attachReplayIntegration).not.toHaveBeenCalled();
  });

  it('initializes core runtime with app=web and never loads replay when both replay rates are 0', async () => {
    const { initErrorTracking, portalErrorTracker, teardownErrorTracking } = await import('./errorTracking');
    teardownCurrent = teardownErrorTracking;

    const siteMeta: ErrorTrackingSource = {
      edition: 'oss',
      cellId: 'local',
      errorTracking: {
        dsn: 'https://public@sentry.example.test/1',
        environment: 'production',
        release: 'v2.0.0',
        sampleRate: 1,
        replaySessionSampleRate: 0,
        replayOnErrorSampleRate: 0,
      },
    };

    await initErrorTracking(siteMeta);

    expect(portalErrorTracker.enabled).toBe(true);
    expect(mocks.loadRuntimeCalled).toHaveBeenCalledTimes(1);
    expect(mocks.initErrorTracker).toHaveBeenCalledWith(
      siteMeta,
      expect.objectContaining({
        app: 'web',
        pathRedactors: expect.arrayContaining([expect.any(RegExp), expect.any(RegExp)]),
      }),
    );
    expect(mocks.loadReplayCalled).not.toHaveBeenCalled();
    expect(mocks.replayModuleLoaded).not.toHaveBeenCalled();
    expect(mocks.attachReplayIntegration).not.toHaveBeenCalled();
  });

  it('lazily loads and attaches replay when replayOnErrorSampleRate > 0', async () => {
    const { PORTAL_PATH_REDACTORS, initErrorTracking, portalErrorTracker, teardownErrorTracking } =
      await import('./errorTracking');
    teardownCurrent = teardownErrorTracking;

    const siteMeta: ErrorTrackingSource = {
      edition: 'oss',
      errorTracking: {
        dsn: 'https://public@sentry.example.test/1',
        replaySessionSampleRate: 0,
        replayOnErrorSampleRate: 1,
      },
    };

    await initErrorTracking(siteMeta);

    expect(portalErrorTracker.enabled).toBe(true);
    expect(mocks.loadRuntimeCalled).toHaveBeenCalledTimes(1);
    expect(mocks.loadReplayCalled).toHaveBeenCalledTimes(1);
    expect(mocks.replayModuleLoaded).toHaveBeenCalledTimes(1);
    expect(mocks.attachReplayIntegration).toHaveBeenCalledWith({
      pathRedactors: [...PORTAL_PATH_REDACTORS],
      replaySessionSampleRate: 0,
      replayOnErrorSampleRate: 1,
    });
  });

  it('lazily loads and attaches replay when replaySessionSampleRate > 0 and tears down cleanly', async () => {
    const { PORTAL_PATH_REDACTORS, initErrorTracking, portalErrorTracker, teardownErrorTracking } =
      await import('./errorTracking');
    teardownCurrent = teardownErrorTracking;

    await initErrorTracking({
      edition: 'oss',
      errorTracking: {
        dsn: 'https://public@sentry.example.test/1',
        replaySessionSampleRate: 0.25,
        replayOnErrorSampleRate: 0,
      },
    });

    expect(portalErrorTracker.enabled).toBe(true);
    expect(mocks.loadRuntimeCalled).toHaveBeenCalledTimes(1);
    expect(mocks.loadReplayCalled).toHaveBeenCalledTimes(1);
    expect(mocks.replayModuleLoaded).toHaveBeenCalledTimes(1);
    expect(mocks.attachReplayIntegration).toHaveBeenCalledWith({
      pathRedactors: [...PORTAL_PATH_REDACTORS],
      replaySessionSampleRate: 0.25,
      replayOnErrorSampleRate: 0,
    });

    teardownErrorTracking();
    teardownCurrent = null;
    expect(portalErrorTracker.enabled).toBe(false);
    expect(mocks.trackerUninstallGlobalHandlers).toHaveBeenCalledTimes(1);
    expect(mocks.trackerClose).toHaveBeenCalledWith(0);
  });

  it('redacts tenant invite path tokens and email-change cancel fragment tokens while preserving non-secret routes', async () => {
    const { scrubErrorEvent } = await vi.importActual<typeof ApiSdk>('@memoh/api-sdk');
    const { PORTAL_PATH_REDACTORS, initErrorTracking, teardownErrorTracking } = await import('./errorTracking');
    teardownCurrent = teardownErrorTracking;

    await initErrorTracking({
      edition: 'oss',
      errorTracking: { dsn: 'https://public@sentry.example.test/1' },
    });
    expect(mocks.initErrorTracker).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({ pathRedactors: [...PORTAL_PATH_REDACTORS] }),
    );

    const scrubbed = scrubErrorEvent(
      {
        type: undefined,
        request: {
          url: 'https://portal.example.test/teams/invites/inv_live_secret_98765?utm=campaign',
        },
        message: 'Failed on /teams/invites/inv_live_secret_98765 and #mc_ecc_secret_cancel_43210',
        exception: {
          values: [
            {
              value: 'Cancel token mc_ecc_bare_secret_111 rejected',
            },
          ],
        },
        breadcrumbs: [
          {
            category: 'navigation',
            data: {
              from: '/teams/invites/inv_live_secret_98765',
              to: '/settings/email-change#mc_ecc_secret_cancel_43210',
            },
          },
          {
            category: 'navigation',
            data: {
              from: '/settings/account',
              to: '/notifications',
            },
          },
        ],
        extra: {
          cancelUrl: 'https://portal.example.test/settings/email-change#mc_ecc_secret_cancel_43210',
        },
      },
      { pathRedactors: PORTAL_PATH_REDACTORS },
    );

    const serialized = JSON.stringify(scrubbed);
    expect(serialized).not.toContain('inv_live_secret_98765');
    expect(serialized).not.toContain('secret_cancel_43210');
    expect(serialized).not.toContain('bare_secret_111');

    expect(scrubbed.request?.url).toBe('https://portal.example.test/teams/invites/[REDACTED]?utm=[REDACTED]');
    expect(scrubbed.message).toBe('Failed on /teams/invites/[REDACTED] and #mc_ecc_[REDACTED]');
    expect(scrubbed.exception?.values?.[0]?.value).toBe('Cancel token mc_ecc_[REDACTED] rejected');
    expect(scrubbed.breadcrumbs?.[0]?.data).toEqual({
      from: '/teams/invites/[REDACTED]',
      to: '/settings/email-change#mc_ecc_[REDACTED]',
    });
    expect(scrubbed.breadcrumbs?.[1]?.data).toEqual({
      from: '/settings/account',
      to: '/notifications',
    });
    expect(scrubbed.extra?.cancelUrl).toBe('https://portal.example.test/settings/email-change#mc_ecc_[REDACTED]');
  });

  it('redacts bare workspace enrollment codes, machine credentials, PATs, and tenant keys', async () => {
    const { scrubErrorEvent } = await vi.importActual<typeof ApiSdk>('@memoh/api-sdk');
    const { PORTAL_PATH_REDACTORS } = await import('./errorTracking');
    const scrubbed = scrubErrorEvent(
      {
        type: undefined,
        message:
          'Failed with mc_enr_live_ENROLLMENTSECRET1234567890ABCDEF and mc_wk_live_MACHINESECRET1234567890ABCDEF',
        exception: {
          values: [
            {
              value: 'Rejected mc_pat_live_PATSECRET1234567890ABCDEF and mc_tk_live_TENANTSECRET1234567890ABCDEF',
            },
          ],
        },
        breadcrumbs: [
          {
            category: 'console',
            message: 'pipe mc_enr_live_ENROLLMENTSECRET1234567890ABCDEF',
          },
        ],
      },
      { pathRedactors: PORTAL_PATH_REDACTORS },
    );

    const serialized = JSON.stringify(scrubbed);
    expect(serialized).not.toContain('ENROLLMENTSECRET1234567890ABCDEF');
    expect(serialized).not.toContain('MACHINESECRET1234567890ABCDEF');
    expect(serialized).not.toContain('PATSECRET1234567890ABCDEF');
    expect(serialized).not.toContain('TENANTSECRET1234567890ABCDEF');
    expect(scrubbed.message).toBe('Failed with mc_enr_[REDACTED] and mc_wk_[REDACTED]');
    expect(scrubbed.exception?.values?.[0]?.value).toBe('Rejected mc_pat_[REDACTED] and mc_tk_[REDACTED]');
    expect(scrubbed.breadcrumbs?.[0]?.message).toBe('pipe mc_enr_[REDACTED]');
  });
});
