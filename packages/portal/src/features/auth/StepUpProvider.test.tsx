import { Code, ConnectError } from '@connectrpc/connect';
import { MemohApiError } from '@memoh/api-sdk';
import { ModalShell, UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState, type ReactElement } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { STEP_UP_REQUIRED_CODE, isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { WebAuthnCanceledError } from '#shared/lib/webauthnErrors';
import { useStepUp } from '#shared/auth/stepUpContext';
import { setActiveLocale } from '#shared/i18n';
import { StepUpProvider } from './StepUpProvider';

const mocks = vi.hoisted(() => ({
  beginStepUp: vi.fn<(req?: unknown) => Promise<unknown>>(),
  verifyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyStepUp: vi.fn<() => Promise<unknown>>(),
  finishPasskeyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  performPasskeyAssertion: vi.fn<(optionsJson: string) => Promise<string>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    beginStepUp: mocks.beginStepUp,
    verifyStepUp: mocks.verifyStepUp,
    beginPasskeyStepUp: mocks.beginPasskeyStepUp,
    finishPasskeyStepUp: mocks.finishPasskeyStepUp,
  },
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
}));

vi.mock('#shared/lib/webauthn', () => ({
  supportsWebAuthn: mocks.supportsWebAuthn,
  performPasskeyAssertion: mocks.performPasskeyAssertion,
}));

function apiError(overrides: { readonly code: string; readonly kind: MemohApiError['kind']; readonly status: number }) {
  return new MemohApiError({
    message: overrides.code,
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

const stepUpRequired = () => apiError({ code: STEP_UP_REQUIRED_CODE, kind: 'permission_denied', status: 403 });
const sessionExpired = () => apiError({ code: 'auth.unauthenticated', kind: 'unauthenticated', status: 401 });

let queryClient: QueryClient;

function renderWithQueryClient(ui: ReactElement) {
  return render(<QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>);
}

function StepUpHarness({ action }: { readonly action: () => Promise<string> }) {
  const { runWithStepUp } = useStepUp();
  const [status, setStatus] = useState('idle');

  async function trigger() {
    try {
      const value = await runWithStepUp(action);
      setStatus(`ok:${value}`);
    } catch (error) {
      if (isStepUpCanceledError(error)) {
        setStatus('canceled');
        return;
      }
      setStatus(`err:${error instanceof Error ? error.message : 'unknown'}`);
    }
  }

  return (
    <div>
      <button type="button" onClick={() => void trigger()}>
        Run sensitive action
      </button>
      <div data-testid="result">{status}</div>
    </div>
  );
}

function ConcurrentStepUpHarness() {
  const { requestStepUp } = useStepUp();
  const [results, setResults] = useState<string>('');
  return (
    <div>
      <button
        type="button"
        onClick={() => {
          void Promise.all([requestStepUp(), requestStepUp()]).then(([a, b]) => setResults(`${a},${b}`));
        }}
      >
        Trigger twice
      </button>
      <div data-testid="concurrent-results">{results}</div>
    </div>
  );
}

describe('StepUpProvider', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    mocks.supportsWebAuthn.mockReturnValue(false);
    mocks.getSiteMeta.mockResolvedValue({ capabilities: { features: ['iam.passkey'] } });
  });

  afterEach(() => {
    cleanup();
  });

  it('intercepts iam.step_up_required by error code, verifies step-up, and replays the action once', async () => {
    const user = userEvent.setup();
    const stepUpErr = new MemohApiError({
      kind: 'permission_denied',
      code: STEP_UP_REQUIRED_CODE,
      status: 403,
      message: 'Recent strong verification required',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpErr).mockResolvedValueOnce('deleted');

    mocks.beginStepUp.mockResolvedValue({
      methods: ['totp', 'email_otp'],
      challengeId: 'chal_email_should_not_be_sent_for_totp',
    });
    mocks.verifyStepUp.mockResolvedValue({});

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));

    const totpGroup = await screen.findByLabelText('Authenticator code');
    expect(totpGroup.closest('[data-sentry-block]')).toBeTruthy();
    const totpSlots = within(totpGroup).getAllByRole('textbox');
    expect(totpSlots).toHaveLength(6);
    await user.click(totpSlots[0]);
    await user.paste('654321');
    await user.click(screen.getByRole('button', { name: 'Verify & continue' }));

    await waitFor(() => {
      expect(mocks.verifyStepUp).toHaveBeenCalledWith({
        challengeId: '',
        totpCode: '654321',
        password: '',
        otpCode: '',
      });
    });
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('ok:deleted');
    });
    expect(action).toHaveBeenCalledTimes(2);
  });

  it('throws StepUpCanceledError when the user cancels the Step-Up modal instead of rethrowing raw iam.step_up_required', async () => {
    const user = userEvent.setup();
    const stepUpErr = new MemohApiError({
      kind: 'permission_denied',
      code: STEP_UP_REQUIRED_CODE,
      status: 403,
      message: 'Recent strong verification required',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpErr);

    mocks.beginStepUp.mockResolvedValue({
      methods: ['totp'],
      challengeId: '',
    });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    await screen.findByLabelText('Authenticator code');

    await user.click(screen.getByRole('button', { name: 'Cancel' }));

    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('canceled');
    });
    expect(action).toHaveBeenCalledTimes(1);
    expect(mocks.verifyStepUp).not.toHaveBeenCalled();
  });

  it('rethrows non-step-up errors immediately without opening the dialog', async () => {
    const otherErr = new MemohApiError({
      kind: 'permission_denied',
      code: 'iam.forbidden',
      status: 403,
      message: 'Not allowed',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(otherErr);

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));

    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('err:Not allowed');
    });
    expect(mocks.beginStepUp).not.toHaveBeenCalled();
    expect(action).toHaveBeenCalledTimes(1);
  });

  it('guards concurrent requestStepUp calls while beginStepUp is loading and locks dialog close mid-submit', async () => {
    const user = userEvent.setup();
    let resolveBegin!: (val: unknown) => void;
    let resolveVerify!: (val: unknown) => void;
    mocks.beginStepUp.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveBegin = resolve;
        }),
    );
    mocks.verifyStepUp.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveVerify = resolve;
        }),
    );

    renderWithQueryClient(
      <StepUpProvider>
        <ConcurrentStepUpHarness />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Trigger twice' }));
    expect(mocks.beginStepUp).toHaveBeenCalledTimes(1);

    resolveBegin({ methods: ['password'], challengeId: '' });

    const passwordInput = await screen.findByLabelText<HTMLInputElement>('Current password');
    expect(passwordInput.closest('[data-sentry-block]')).toBeTruthy();
    await user.type(passwordInput, 'my-secret');
    const verifyBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Verify & continue' });
    await user.click(verifyBtn);

    await waitFor(() => {
      expect(verifyBtn.getAttribute('data-loading')).toBe('true');
      expect(passwordInput.disabled).toBe(true);
    });

    // Escape must not close the StepUp dialog while verifyStepUp is pending.
    await user.keyboard('{Escape}');
    expect(screen.getByRole('dialog')).toBeTruthy();

    resolveVerify({});
    await waitFor(() => {
      expect(screen.getByTestId('concurrent-results').textContent).toBe('true,false');
    });
  });

  it('intercepts ConnectError-wrapped MemohApiError from transport interceptors, completes email OTP step-up over ModalShell, and replays once', async () => {
    const user = userEvent.setup();
    const innerErr = new MemohApiError({
      kind: 'permission_denied',
      code: STEP_UP_REQUIRED_CODE,
      status: 403,
      message: 'recent verification is required',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });
    // Connect client runUnaryCall re-wraps non-ConnectError thrown by apiErrorInterceptor into ConnectError(Unknown, cause).
    const wrappedErr = new ConnectError(innerErr.message, Code.Unknown, undefined, undefined, innerErr);
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(wrappedErr).mockResolvedValueOnce('enrolled');
    const onModalOpenChange = vi.fn<(open: boolean) => void>();

    mocks.beginStepUp.mockResolvedValue({
      methods: ['email_otp'],
      challengeId: 'chal_email_stepup_1',
    });
    mocks.verifyStepUp.mockResolvedValue({});

    renderWithQueryClient(
      <UiLabelsProvider labels={{ close: 'Close', navigation: 'Navigation', settings: 'Settings' }}>
        <StepUpProvider>
          <ModalShell open onOpenChange={onModalOpenChange} title="Account">
            <StepUpHarness action={action} />
          </ModalShell>
        </StepUpProvider>
      </UiLabelsProvider>,
    );

    await user.click(screen.getByRole('button', { name: 'Run sensitive action' }));

    const otpGroup = await screen.findByLabelText('Email verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    expect(otpSlots).toHaveLength(6);
    const firstSlot = otpSlots[0];
    expect(firstSlot).toBeTruthy();
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('123456');
    await user.click(screen.getByRole('button', { name: 'Verify & continue' }));

    await waitFor(() => {
      expect(mocks.verifyStepUp).toHaveBeenCalledWith({
        challengeId: 'chal_email_stepup_1',
        totpCode: '',
        password: '',
        otpCode: '123456',
      });
    });
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('ok:enrolled');
    });
    expect(action).toHaveBeenCalledTimes(2);
    expect(onModalOpenChange).not.toHaveBeenCalledWith(false);
  });

  it('shows an actionable warning and a Cancel footer when passkey is the only method but WebAuthn is unavailable', async () => {
    const user = userEvent.setup();
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: ['passkey'], challengeId: '' });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    expect(await screen.findByText(/Passkey verification isn't available here/)).toBeTruthy();
    expect(screen.getByText(/Use a recovery code in Account settings/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
    expect(screen.queryByPlaceholderText(/XXXX-XXXX/)).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('canceled');
    });
  });

  it('explains that no verification method is available when the server advertises none', async () => {
    const user = userEvent.setup();
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: [], challengeId: '' });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    expect(await screen.findByText(/No verification method is available/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('canceled');
    });
  });

  it('offers lost-passkey guidance and Cancel when passkey is the sole method, and stays silent on prompt dismissal', async () => {
    const user = userEvent.setup();
    mocks.supportsWebAuthn.mockReturnValue(true);
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired()).mockResolvedValueOnce('done');
    mocks.beginStepUp.mockResolvedValue({ methods: ['passkey'], challengeId: '' });
    mocks.beginPasskeyStepUp.mockResolvedValue({ challengeId: 'pk_1', optionsJson: '{}' });
    mocks.performPasskeyAssertion
      .mockRejectedValueOnce(new WebAuthnCanceledError())
      .mockResolvedValueOnce('{"id":"cred"}');
    mocks.finishPasskeyStepUp.mockResolvedValue({});
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries');

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    const passkeyButton = await screen.findByRole('button', { name: 'Verify with Passkey' });
    expect(
      screen.getByText(
        'Passkey on another device? Select Verify with Passkey to scan a QR code with your phone or use a security key.',
      ),
    ).toBeTruthy();
    expect(screen.getByText(/Lost your passkey\?/)).toBeTruthy();
    expect(screen.getByText(/Just signed in without a two-factor prompt\?/)).toBeTruthy();
    expect(screen.getByText(/Use a recovery code in Account settings/)).toBeTruthy();
    expect(screen.queryByPlaceholderText(/XXXX-XXXX/)).toBeNull();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeTruthy();

    await user.click(passkeyButton);
    await waitFor(() => {
      expect(mocks.performPasskeyAssertion).toHaveBeenCalledTimes(1);
    });
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(mocks.finishPasskeyStepUp).not.toHaveBeenCalled();

    await user.click(screen.getByRole('button', { name: 'Verify with Passkey' }));
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('ok:done');
    });
    expect(mocks.finishPasskeyStepUp).toHaveBeenCalledWith({ challengeId: 'pk_1', assertionJson: '{"id":"cred"}' });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
  });

  it('hides the passkey option once site metadata shows the instance disabled passkeys', async () => {
    mocks.supportsWebAuthn.mockReturnValue(true);
    mocks.getSiteMeta.mockResolvedValue({ capabilities: { features: [] } });
    queryClient.setQueryData(portalQueryKeys.siteMeta, { capabilities: { features: [] } });
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: ['passkey', 'totp'], challengeId: '' });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    await screen.findByLabelText('Authenticator code');
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
  });

  it('shows cross-device passkey guidance when passkey is offered alongside an authenticator app', async () => {
    mocks.supportsWebAuthn.mockReturnValue(true);
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: ['passkey', 'totp'], challengeId: '' });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    expect(await screen.findByRole('button', { name: 'Verify with Passkey' })).toBeTruthy();
    expect(
      screen.getByText(
        'Passkey on another device? Select Verify with Passkey to scan a QR code with your phone or use a security key.',
      ),
    ).toBeTruthy();
    expect(screen.getByLabelText('Authenticator code')).toBeTruthy();
    expect(screen.queryByText(/Lost your passkey\?/)).toBeNull();
  });

  it('closes the dialog and rethrows session expiry instead of masking it as a Step-Up cancel', async () => {
    const user = userEvent.setup();
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: ['totp'], challengeId: '' });
    mocks.verifyStepUp.mockRejectedValueOnce(sessionExpired());

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    const totpGroup = await screen.findByLabelText('Authenticator code');
    const [firstSlot] = within(totpGroup).getAllByRole('textbox');
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('123456');
    await user.click(screen.getByRole('button', { name: 'Verify & continue' }));

    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('err:auth.unauthenticated');
    });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('rethrows session expiry from beginStepUp so the global sign-out handler can run', async () => {
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockRejectedValueOnce(sessionExpired());

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('err:auth.unauthenticated');
    });
  });

  it('clears the code and keeps the dialog open after a wrong authenticator code', async () => {
    const user = userEvent.setup();
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp.mockResolvedValue({ methods: ['totp'], challengeId: '' });
    mocks.verifyStepUp.mockRejectedValueOnce(
      apiError({ code: 'iam.mfa_invalid', kind: 'unauthenticated', status: 401 }),
    );

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    const totpGroup = await screen.findByLabelText('Authenticator code');
    const slots = within(totpGroup).getAllByRole<HTMLInputElement>('textbox');
    if (slots[0]) {
      await user.click(slots[0]);
    }
    await user.paste('111111');
    await user.click(screen.getByRole('button', { name: 'Verify & continue' }));

    await waitFor(() => {
      expect(mocks.verifyStepUp).toHaveBeenCalledTimes(1);
      expect(slots.every((slot) => slot.value === '')).toBe(true);
    });
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(screen.getByTestId('result').textContent).toBe('idle');
  });

  it('switches between password and email code when both are advertised and verifies with the email challenge', async () => {
    const user = userEvent.setup();
    const action = vi
      .fn<() => Promise<string>>()
      .mockRejectedValueOnce(stepUpRequired())
      .mockResolvedValueOnce('changed');
    mocks.beginStepUp
      .mockResolvedValueOnce({ methods: ['password', 'email_otp'], challengeId: '' })
      .mockResolvedValueOnce({ methods: ['email_otp'], challengeId: 'chal_email_switch' });
    mocks.verifyStepUp.mockResolvedValue({});

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    await screen.findByLabelText('Current password');
    await user.click(screen.getByRole('button', { name: 'Use email code instead' }));

    const otpGroup = await screen.findByLabelText('Email verification code');
    expect(mocks.beginStepUp).toHaveBeenCalledTimes(2);
    expect(mocks.beginStepUp).toHaveBeenNthCalledWith(1, {});
    expect(mocks.beginStepUp).toHaveBeenNthCalledWith(2, { preferredMethod: 'email_otp' });
    expect(screen.getByRole<HTMLButtonElement>('button', { name: /Resend in \d+s/ }).disabled).toBe(true);
    expect(screen.getByRole('button', { name: 'Use password instead' })).toBeTruthy();

    const [firstSlot] = within(otpGroup).getAllByRole('textbox');
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('246810');
    await user.click(screen.getByRole('button', { name: 'Verify & continue' }));

    await waitFor(() => {
      expect(mocks.verifyStepUp).toHaveBeenCalledWith({
        challengeId: 'chal_email_switch',
        totpCode: '',
        password: '',
        otpCode: '246810',
      });
    });
    await waitFor(() => {
      expect(screen.getByTestId('result').textContent).toBe('ok:changed');
    });
  });

  it('passes preferredMethod email_otp when resending an email verification code', async () => {
    const user = userEvent.setup();
    const action = vi.fn<() => Promise<string>>().mockRejectedValueOnce(stepUpRequired());
    mocks.beginStepUp
      .mockResolvedValueOnce({ methods: ['email_otp'], challengeId: '' })
      .mockResolvedValueOnce({ methods: ['email_otp'], challengeId: 'chal_email_resent' });

    renderWithQueryClient(
      <StepUpProvider>
        <StepUpHarness action={action} />
      </StepUpProvider>,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Run sensitive action' }));
    await screen.findByLabelText('Email verification code');
    const resendBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Resend code' });
    expect(resendBtn.disabled).toBe(false);
    await user.click(resendBtn);

    await waitFor(() => {
      expect(mocks.beginStepUp).toHaveBeenNthCalledWith(2, { preferredMethod: 'email_otp' });
    });
  });
});
