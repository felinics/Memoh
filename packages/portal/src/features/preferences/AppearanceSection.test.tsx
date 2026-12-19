import { create } from '@bufbuild/protobuf';
import {
  GetMeResponseSchema,
  MemohApiError,
  UpdateMyProfileResponseSchema,
  UserSchema,
  type GetMeResponse,
  type UpdateMyProfileResponse,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { accountClient } from '#shared/api/clients';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { reconcileSignInLocale, resetLoginLocaleState } from '#shared/auth/loginLocale';
import { SUPPORTED_LOCALES, getActiveLocale, setActiveLocale } from '#shared/i18n';

const ZH_CN_LABEL = SUPPORTED_LOCALES.find((entry) => entry.code === 'zh-CN')?.label ?? 'zh-CN';
const JA_JP_LABEL = SUPPORTED_LOCALES.find((entry) => entry.code === 'ja-JP')?.label ?? 'ja-JP';
import { AppearanceSection } from './AppearanceSection';

function createUser(locale: string) {
  return create(UserSchema, {
    id: 'usr_pref_1',
    email: 'owner@example.com',
    displayName: 'Owner',
    locale,
  });
}

function createQueryClientWithMe(locale: string): QueryClient {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
  queryClient.setQueryData<GetMeResponse>(
    portalQueryKeys.me,
    create(GetMeResponseSchema, {
      user: createUser(locale),
    }),
  );
  return queryClient;
}

describe('AppearanceSection locale persistence', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    resetLoginLocaleState('logout');
  });

  afterEach(() => {
    cleanup();
    resetLoginLocaleState('logout');
    setActiveLocale('en-US');
    vi.restoreAllMocks();
  });

  it('persists display language via updateMyProfile, updates me cache, and survives page reload', async () => {
    const user = userEvent.setup();
    let serverLocale = 'en-US';
    const updateSpy = vi.spyOn(accountClient, 'updateMyProfile').mockImplementation(async (req) => {
      if (req.locale) {
        serverLocale = req.locale;
      }
      return create(UpdateMyProfileResponseSchema, {
        user: createUser(serverLocale),
      });
    });

    const queryClient = createQueryClientWithMe(serverLocale);
    await reconcileSignInLocale({ id: 'usr_pref_1', locale: serverLocale });
    expect(getActiveLocale()).toBe('en-US');

    render(
      <QueryClientProvider client={queryClient}>
        <PortalErrorProvider>
          <AppearanceSection />
        </PortalErrorProvider>
      </QueryClientProvider>,
    );

    // Language row appears before Theme row.
    const languageLabel = screen.getByText('Display language');
    const themeLabel = screen.getByText('Color mode');
    expect(languageLabel.compareDocumentPosition(themeLabel) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    const select = screen.getByRole('combobox', { name: 'Display language' });
    await user.click(select);
    await user.click(await screen.findByRole('option', { name: ZH_CN_LABEL }));

    expect(getActiveLocale()).toBe('zh-CN');
    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith({ locale: 'zh-CN' });
      expect(queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.locale).toBe('zh-CN');
    });

    // Simulate a fresh page reload where in-memory sync state resets and GetMe returns the saved server profile.
    resetLoginLocaleState();
    await reconcileSignInLocale({ id: 'usr_pref_1', locale: serverLocale });
    expect(getActiveLocale()).toBe('zh-CN');
  });

  it('rolls back locale and displays a localized error toast with Reference ID on 5xx failure', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');
    let rejectUpdate!: (reason?: unknown) => void;
    vi.spyOn(accountClient, 'updateMyProfile').mockImplementationOnce(
      () =>
        new Promise<UpdateMyProfileResponse>((_resolve, reject) => {
          rejectUpdate = reject;
        }),
    );

    const queryClient = createQueryClientWithMe('en-US');

    render(
      <QueryClientProvider client={queryClient}>
        <PortalErrorProvider>
          <AppearanceSection />
        </PortalErrorProvider>
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole('combobox', { name: 'Display language' }));
    await user.click(await screen.findByRole('option', { name: ZH_CN_LABEL }));
    expect(getActiveLocale()).toBe('zh-CN');

    rejectUpdate(
      new MemohApiError({
        kind: 'internal',
        status: 500,
        code: 'internal',
        message: 'database write failed',
        retryable: true,
        retryAfterMs: null,
        requestId: 'req_locale_500',
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    await waitFor(() => {
      expect(getActiveLocale()).toBe('en-US');
      expect(toastErrorSpy).toHaveBeenCalledTimes(1);
    });
    expect(toastErrorSpy).toHaveBeenCalledWith(expect.stringContaining('req_locale_500'));
    expect(queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.locale).toBe('en-US');
  });

  it('serializes rapid language switches, ignores superseded failure, and updates cache after unmount', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');
    const calls: string[] = [];
    let rejectFirst: ((reason?: unknown) => void) | undefined;
    let resolveSecond: ((value: UpdateMyProfileResponse) => void) | undefined;

    vi.spyOn(accountClient, 'updateMyProfile').mockImplementation((req) => {
      const nextLocale = req.locale ?? '';
      calls.push(nextLocale);
      if (calls.length === 1) {
        return new Promise<UpdateMyProfileResponse>((_resolve, reject) => {
          rejectFirst = reject;
        });
      }
      return new Promise<UpdateMyProfileResponse>((resolve) => {
        resolveSecond = resolve;
      });
    });

    const queryClient = createQueryClientWithMe('en-US');
    const { unmount } = render(
      <QueryClientProvider client={queryClient}>
        <PortalErrorProvider>
          <AppearanceSection />
        </PortalErrorProvider>
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole('combobox'));
    await user.click(await screen.findByRole('option', { name: ZH_CN_LABEL }));
    await user.click(screen.getByRole('combobox'));
    await user.click(await screen.findByRole('option', { name: JA_JP_LABEL }));

    // Unmount Settings immediately while both saves are still pending.
    unmount();

    await waitFor(() => {
      expect(calls).toEqual(['zh-CN']);
    });

    rejectFirst?.(new Error('transient timeout'));

    await waitFor(() => {
      expect(calls).toEqual(['zh-CN', 'ja-JP']);
    });

    // Superseded first failure must not roll back or toast while the second choice is active.
    expect(getActiveLocale()).toBe('ja-JP');
    expect(toastErrorSpy).not.toHaveBeenCalled();

    resolveSecond?.(
      create(UpdateMyProfileResponseSchema, {
        user: createUser('ja-JP'),
      }),
    );

    await waitFor(() => {
      expect(queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.locale).toBe('ja-JP');
    });
    expect(getActiveLocale()).toBe('ja-JP');
    expect(toastErrorSpy).not.toHaveBeenCalled();
  });
});
