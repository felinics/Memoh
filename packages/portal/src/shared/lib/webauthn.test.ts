import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  isConditionalMediationAvailable,
  performConditionalPasskeyAssertion,
  performPasskeyAssertion,
  supportsWebAuthn,
} from './webauthn';

class MockPublicKeyCredential {
  readonly id: string;
  readonly rawId: ArrayBuffer;
  readonly type = 'public-key' as const;
  readonly response: AuthenticatorAssertionResponse;

  static isConditionalMediationAvailable?: () => Promise<boolean>;

  constructor(id: string) {
    this.id = id;
    this.rawId = new Uint8Array([1, 2, 3]).buffer;
    this.response = {
      authenticatorData: new Uint8Array([4, 5]).buffer,
      clientDataJSON: new Uint8Array([6, 7]).buffer,
      signature: new Uint8Array([8, 9]).buffer,
      userHandle: new Uint8Array([10]).buffer,
    };
  }
}

function installWebAuthnMock(options?: {
  get?: (opts?: CredentialRequestOptions) => Promise<Credential | null>;
  conditionalAvailable?: () => Promise<boolean>;
}) {
  MockPublicKeyCredential.isConditionalMediationAvailable = options?.conditionalAvailable;
  vi.stubGlobal('PublicKeyCredential', MockPublicKeyCredential);
  vi.stubGlobal('window', {
    PublicKeyCredential: MockPublicKeyCredential,
  });
  vi.stubGlobal('navigator', {
    credentials: {
      get: options?.get ?? vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>(),
      create: vi.fn<() => Promise<Credential | null>>(),
    },
  });
}

afterEach(() => {
  MockPublicKeyCredential.isConditionalMediationAvailable = undefined;
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('webauthn helpers', () => {
  const sampleAssertionOptions = JSON.stringify({
    publicKey: {
      challenge: 'AQID',
      rpId: 'localhost',
      timeout: 60_000,
      userVerification: 'preferred',
    },
  });

  it('reports unsupported outside browser WebAuthn environments', async () => {
    expect(supportsWebAuthn()).toBe(false);
    await expect(isConditionalMediationAvailable()).resolves.toBe(false);
  });

  it('detects WebAuthn and Conditional UI availability safely', async () => {
    installWebAuthnMock({
      conditionalAvailable: () => Promise.resolve(true),
    });
    expect(supportsWebAuthn()).toBe(true);
    await expect(isConditionalMediationAvailable()).resolves.toBe(true);

    installWebAuthnMock({
      conditionalAvailable: () => Promise.resolve(false),
    });
    await expect(isConditionalMediationAvailable()).resolves.toBe(false);

    installWebAuthnMock({
      conditionalAvailable: () => Promise.reject(new Error('denied')),
    });
    await expect(isConditionalMediationAvailable()).resolves.toBe(false);

    installWebAuthnMock({ conditionalAvailable: undefined });
    await expect(isConditionalMediationAvailable()).resolves.toBe(false);
  });

  it('performs explicit passkey assertion and serializes response payload', async () => {
    const getMock = vi
      .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-1'));
    installWebAuthnMock({ get: getMock });

    const serialized = await performPasskeyAssertion(sampleAssertionOptions);
    expect(getMock).toHaveBeenCalledOnce();
    const callArg = getMock.mock.calls[0]?.[0] as CredentialRequestOptions | undefined;
    expect(callArg?.mediation).toBeUndefined();
    expect(callArg?.publicKey?.rpId).toBe('localhost');

    const parsed = JSON.parse(serialized) as {
      id: string;
      type: string;
      response: { authenticatorData: string; clientDataJSON: string; signature: string; userHandle: string | null };
    };
    expect(parsed.id).toBe('cred-1');
    expect(parsed.type).toBe('public-key');
    expect(parsed.response.userHandle).toBe('Cg');
  });

  it('passes mediation=conditional and signal for Conditional UI and returns null on abort', async () => {
    const controller = new AbortController();
    const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>().mockImplementation(
      (opts?: CredentialRequestOptions) =>
        new Promise<Credential | null>((_resolve, reject) => {
          opts?.signal?.addEventListener('abort', () => {
            reject(new DOMException('The operation was aborted.', 'AbortError'));
          });
        }),
    );
    installWebAuthnMock({ get: getMock });

    const pending = performConditionalPasskeyAssertion(sampleAssertionOptions, controller.signal);
    expect(getMock).toHaveBeenCalledOnce();
    const callArg = getMock.mock.calls[0]?.[0] as CredentialRequestOptions | undefined;
    expect(callArg?.mediation).toBe('conditional');
    expect(callArg?.signal).toBe(controller.signal);

    controller.abort();
    await expect(pending).resolves.toBeNull();
  });

  it('serializes credential returned by Conditional UI assertion', async () => {
    const controller = new AbortController();
    const getMock = vi
      .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-autofill'));
    installWebAuthnMock({ get: getMock });

    const serialized = await performConditionalPasskeyAssertion(sampleAssertionOptions, controller.signal);
    expect(serialized).not.toBeNull();
    expect((JSON.parse(serialized ?? '{}') as { id?: string }).id).toBe('cred-autofill');
  });

  it('returns null without calling navigator.credentials.get when signal is already aborted', async () => {
    const controller = new AbortController();
    controller.abort();
    const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>();
    installWebAuthnMock({ get: getMock });

    await expect(performConditionalPasskeyAssertion(sampleAssertionOptions, controller.signal)).resolves.toBeNull();
    expect(getMock).not.toHaveBeenCalled();
  });
});
