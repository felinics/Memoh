import { MemohApiError } from '@memoh/api-sdk';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { STEP_UP_REQUIRED_CODE } from '#shared/api/errors';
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
});
