import { Code, ConnectError } from '@connectrpc/connect';
import { MemohApiError } from '@memoh/api-sdk';
import { ModalShell, UiLabelsProvider } from '@memoh/ui';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { STEP_UP_REQUIRED_CODE, isStepUpCanceledError } from '#shared/api/errors';
import { useStepUp } from '#shared/auth/stepUpContext';
import { setActiveLocale } from '#shared/i18n';
import { StepUpProvider } from './StepUpProvider';

const mocks = vi.hoisted(() => ({
  beginStepUp: vi.fn<() => Promise<unknown>>(),
  verifyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyStepUp: vi.fn<() => Promise<unknown>>(),
  finishPasskeyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    beginStepUp: mocks.beginStepUp,
    verifyStepUp: mocks.verifyStepUp,
    beginPasskeyStepUp: mocks.beginPasskeyStepUp,
    finishPasskeyStepUp: mocks.finishPasskeyStepUp,
  },
}));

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

    render(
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

    render(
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

    render(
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

    render(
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

    render(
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
});
