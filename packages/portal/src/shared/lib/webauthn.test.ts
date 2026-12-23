import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  extractPasskeyCredentialId,
  getWebAuthnClientCapabilities,
  isConditionalCreationAvailable,
  isConditionalMediationAvailable,
  isImmediatePasskeyAvailable,
  isPlatformAuthenticatorAvailable,
  performConditionalPasskeyAssertion,
  performConditionalPasskeyRegistration,
  performImmediatePasskeyAssertion,
  performPasskeyAssertion,
  performPasskeyRegistration,
  signalAllAcceptedPasskeyCredentials,
  signalCurrentPasskeyUserDetails,
  signalUnknownPasskeyCredential,
  supportsWebAuthn,
  userIdToWebAuthnHandle,
} from './webauthn';
import {
  WebAuthnCanceledError,
  WebAuthnCeremonyError,
  classifyWebAuthnError,
  isWebAuthnCanceledError,
  isWebAuthnCeremonyError,
} from './webauthnErrors';

class MockPublicKeyCredential {
  readonly id: string;
  readonly rawId: ArrayBuffer;
  readonly type = 'public-key' as const;
  readonly response: AuthenticatorAssertionResponse | AuthenticatorAttestationResponse;

  static isConditionalMediationAvailable?: () => Promise<boolean>;
  static isUserVerifyingPlatformAuthenticatorAvailable?: () => Promise<boolean>;
  static getClientCapabilities?: () => Promise<Record<string, unknown>>;
  static signalUnknownCredential?: (options: { rpId: string; credentialId: string }) => Promise<void>;
  static signalAllAcceptedCredentials?: (options: {
    rpId: string;
    userId: string;
    allAcceptedCredentialIds: string[];
  }) => Promise<void>;
  static signalCurrentUserDetails?: (options: {
    rpId: string;
    userId: string;
    name: string;
    displayName: string;
  }) => Promise<void>;

  constructor(id: string, kind: 'assertion' | 'attestation' = 'assertion') {
    this.id = id;
    this.rawId = new Uint8Array([1, 2, 3]).buffer;
    if (kind === 'attestation') {
      const attestationResponse: AuthenticatorAttestationResponse = {
        attestationObject: new Uint8Array([11, 12]).buffer,
        clientDataJSON: new Uint8Array([6, 7]).buffer,
        getAuthenticatorData: () => new Uint8Array([4, 5]).buffer,
        getPublicKey: () => new Uint8Array([13, 14]).buffer,
        getPublicKeyAlgorithm: () => -7,
        getTransports: () => ['internal', 'hybrid'],
      };
      this.response = attestationResponse;
      return;
    }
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
  create?: (opts?: CredentialCreationOptions) => Promise<Credential | null>;
  conditionalAvailable?: () => Promise<boolean>;
  platformAvailable?: () => Promise<boolean>;
  clientCapabilities?: () => Promise<Record<string, unknown>>;
  signalUnknownCredential?: (opts: { rpId: string; credentialId: string }) => Promise<void>;
  signalAllAcceptedCredentials?: (opts: {
    rpId: string;
    userId: string;
    allAcceptedCredentialIds: string[];
  }) => Promise<void>;
  signalCurrentUserDetails?: (opts: {
    rpId: string;
    userId: string;
    name: string;
    displayName: string;
  }) => Promise<void>;
}) {
  MockPublicKeyCredential.isConditionalMediationAvailable = options?.conditionalAvailable;
  MockPublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = options?.platformAvailable;
  MockPublicKeyCredential.getClientCapabilities = options?.clientCapabilities;
  MockPublicKeyCredential.signalUnknownCredential = options?.signalUnknownCredential;
  MockPublicKeyCredential.signalAllAcceptedCredentials = options?.signalAllAcceptedCredentials;
  MockPublicKeyCredential.signalCurrentUserDetails = options?.signalCurrentUserDetails;
  vi.stubGlobal('PublicKeyCredential', MockPublicKeyCredential);
  vi.stubGlobal('window', {
    PublicKeyCredential: MockPublicKeyCredential,
  });
  vi.stubGlobal('navigator', {
    credentials: {
      get: options?.get ?? vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>(),
      create: options?.create ?? vi.fn<(opts?: CredentialCreationOptions) => Promise<Credential | null>>(),
    },
  });
}

afterEach(() => {
  MockPublicKeyCredential.isConditionalMediationAvailable = undefined;
  MockPublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = undefined;
  MockPublicKeyCredential.getClientCapabilities = undefined;
  MockPublicKeyCredential.signalUnknownCredential = undefined;
  MockPublicKeyCredential.signalAllAcceptedCredentials = undefined;
  MockPublicKeyCredential.signalCurrentUserDetails = undefined;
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
    const callArg = getMock.mock.calls[0]?.[0];
    expect(callArg?.mediation).toBeUndefined();
    expect(callArg?.publicKey?.rpId).toBe('localhost');

    const parsed: unknown = JSON.parse(serialized);
    expect(parsed).toMatchObject({
      id: 'cred-1',
      type: 'public-key',
      response: { userHandle: 'Cg' },
    });
  });

  it('trims kept transports and omits empty or absent transports on allowCredentials and excludeCredentials', async () => {
    const getMock = vi
      .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-transports'));
    const createMock = vi
      .fn<(opts?: CredentialCreationOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-create-transports', 'attestation'));
    installWebAuthnMock({ get: getMock, create: createMock });

    await performPasskeyAssertion(
      JSON.stringify({
        publicKey: {
          challenge: 'AQID',
          rpId: 'localhost',
          allowCredentials: [
            { id: 'AQID', type: 'public-key', transports: [' internal ', 'hybrid', '   '] },
            { id: 'BAUG', type: 'public-key', transports: [] },
            { id: 'BwgJ', type: 'public-key', transports: ['  '] },
            { id: 'CgsM', type: 'public-key' },
          ],
        },
      }),
    );

    const assertionPublicKey = getMock.mock.calls[0]?.[0]?.publicKey;
    const allowList = assertionPublicKey?.allowCredentials ?? [];
    expect(allowList).toHaveLength(4);
    expect(allowList[0]?.transports).toEqual(['internal', 'hybrid']);
    expect(allowList[1] ? 'transports' in allowList[1] : true).toBe(false);
    expect(allowList[2] ? 'transports' in allowList[2] : true).toBe(false);
    expect(allowList[3] ? 'transports' in allowList[3] : true).toBe(false);

    await performPasskeyRegistration(
      JSON.stringify({
        challenge: 'AQID',
        rp: { id: 'localhost', name: 'Memoh' },
        user: { id: 'AQID', name: 'ada@example.com', displayName: 'Ada' },
        pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
        excludeCredentials: [
          { id: 'AQID', type: 'public-key', transports: [' usb '] },
          { id: 'BAUG', type: 'public-key', transports: [] },
        ],
      }),
    );

    const creationPublicKey = createMock.mock.calls[0]?.[0]?.publicKey;
    const excludeList = creationPublicKey?.excludeCredentials ?? [];
    expect(excludeList).toHaveLength(2);
    expect(excludeList[0]?.transports).toEqual(['usb']);
    expect(excludeList[1] ? 'transports' in excludeList[1] : true).toBe(false);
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
    const callArg = getMock.mock.calls[0]?.[0];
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
    const parsed: unknown = JSON.parse(serialized ?? '{}');
    expect(parsed).toMatchObject({ id: 'cred-autofill' });
  });

  it('returns null without calling navigator.credentials.get when signal is already aborted', async () => {
    const controller = new AbortController();
    controller.abort();
    const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>();
    installWebAuthnMock({ get: getMock });

    await expect(performConditionalPasskeyAssertion(sampleAssertionOptions, controller.signal)).resolves.toBeNull();
    expect(getMock).not.toHaveBeenCalled();
  });

  it('classifies browser WebAuthn DOMExceptions into typed cancel and failure errors', () => {
    expect(isWebAuthnCanceledError(classifyWebAuthnError(new DOMException('denied', 'NotAllowedError')))).toBe(true);
    expect(isWebAuthnCanceledError(classifyWebAuthnError(new DOMException('aborted', 'AbortError')))).toBe(true);

    const invalidState = classifyWebAuthnError(new DOMException('excluded', 'InvalidStateError'));
    expect(isWebAuthnCeremonyError(invalidState) && invalidState.reason).toBe('already_registered');
    const security = classifyWebAuthnError(new DOMException('bad rp', 'SecurityError'));
    expect(isWebAuthnCeremonyError(security) && security.reason).toBe('security');
    for (const name of ['NotSupportedError', 'OperationError', 'ConstraintError', 'UnknownError']) {
      const classified = classifyWebAuthnError(new DOMException('failed', name));
      expect(isWebAuthnCeremonyError(classified) && classified.reason).toBe('unsupported');
    }

    const unrelated = new TypeError('network');
    expect(classifyWebAuthnError(unrelated)).toBe(unrelated);
    const alreadyTyped = new WebAuthnCeremonyError('security');
    expect(classifyWebAuthnError(alreadyTyped)).toBe(alreadyTyped);
    expect(isWebAuthnCanceledError({ name: 'WebAuthnCanceledError' })).toBe(true);
    expect(isWebAuthnCeremonyError({ name: 'WebAuthnCeremonyError', reason: 'other' })).toBe(false);
  });

  it('rejects explicit assertion with WebAuthnCanceledError on dismissal or empty credential', async () => {
    installWebAuthnMock({
      get: () =>
        Promise.reject(new DOMException('The operation either timed out or was not allowed.', 'NotAllowedError')),
    });
    await expect(performPasskeyAssertion(sampleAssertionOptions)).rejects.toBeInstanceOf(WebAuthnCanceledError);

    installWebAuthnMock({ get: () => Promise.resolve(null) });
    await expect(performPasskeyAssertion(sampleAssertionOptions)).rejects.toBeInstanceOf(WebAuthnCanceledError);
  });

  it('maps registration InvalidStateError to an already-registered ceremony error', async () => {
    installWebAuthnMock({
      create: () => Promise.reject(new DOMException('credential excluded', 'InvalidStateError')),
    });
    const options = JSON.stringify({
      publicKey: {
        challenge: 'AQID',
        rp: { id: 'localhost', name: 'Memoh' },
        user: { id: 'AQID', name: 'ada@example.com', displayName: 'Ada' },
        pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
      },
    });
    const rejection: unknown = await performPasskeyRegistration(options).catch((error: unknown) => error);
    expect(isWebAuthnCeremonyError(rejection) && rejection.reason).toBe('already_registered');

    installWebAuthnMock({ create: () => Promise.resolve(null) });
    await expect(performPasskeyRegistration(options)).rejects.toBeInstanceOf(WebAuthnCanceledError);
  });

  it('rethrows Conditional UI failures as typed errors while keeping aborts silent', async () => {
    const controller = new AbortController();
    installWebAuthnMock({ get: () => Promise.reject(new DOMException('bad rp', 'SecurityError')) });
    const rejection: unknown = await performConditionalPasskeyAssertion(
      sampleAssertionOptions,
      controller.signal,
    ).catch((error: unknown) => error);
    expect(isWebAuthnCeremonyError(rejection) && rejection.reason).toBe('security');
  });

  it('detects WebAuthn Level 3 client capabilities and platform authenticator availability safely', async () => {
    await expect(getWebAuthnClientCapabilities()).resolves.toEqual({});
    await expect(isPlatformAuthenticatorAvailable()).resolves.toBe(false);
    await expect(isImmediatePasskeyAvailable()).resolves.toBe(false);
    await expect(isConditionalCreationAvailable()).resolves.toBe(false);

    installWebAuthnMock({
      platformAvailable: () => Promise.resolve(true),
      clientCapabilities: () =>
        Promise.resolve({
          immediateGet: true,
          conditionalCreate: true,
          hybridTransport: false,
          ignoredNonBoolean: 'yes',
        }),
    });
    await expect(getWebAuthnClientCapabilities()).resolves.toEqual({
      immediateGet: true,
      conditionalCreate: true,
      hybridTransport: false,
    });
    await expect(isPlatformAuthenticatorAvailable()).resolves.toBe(true);
    await expect(isImmediatePasskeyAvailable()).resolves.toBe(true);
    await expect(isConditionalCreationAvailable()).resolves.toBe(true);

    installWebAuthnMock({
      platformAvailable: () => Promise.reject(new Error('denied')),
      clientCapabilities: () => Promise.reject(new Error('unsupported')),
    });
    await expect(getWebAuthnClientCapabilities()).resolves.toEqual({});
    await expect(isPlatformAuthenticatorAvailable()).resolves.toBe(false);
    await expect(isImmediatePasskeyAvailable()).resolves.toBe(false);
    await expect(isConditionalCreationAvailable()).resolves.toBe(false);
  });

  it('performs Immediate UI Mode passkey assertion and silences NotAllowedError and AbortError', async () => {
    const controller = new AbortController();
    const getMock = vi
      .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-immediate'));
    installWebAuthnMock({ get: getMock });

    const serialized = await performImmediatePasskeyAssertion(sampleAssertionOptions, controller.signal);
    expect(getMock).toHaveBeenCalledOnce();
    const callArg = getMock.mock.calls[0]?.[0];
    expect(callArg ? Reflect.get(callArg, 'uiMode') : undefined).toBe('immediate');
    expect(callArg?.signal).toBe(controller.signal);
    const parsed: unknown = JSON.parse(serialized ?? '{}');
    expect(parsed).toMatchObject({ id: 'cred-immediate' });

    installWebAuthnMock({
      get: () => Promise.reject(new DOMException('No local credential', 'NotAllowedError')),
    });
    await expect(performImmediatePasskeyAssertion(sampleAssertionOptions, controller.signal)).resolves.toBeNull();

    installWebAuthnMock({
      get: () => Promise.reject(new DOMException('Aborted', 'AbortError')),
    });
    await expect(performImmediatePasskeyAssertion(sampleAssertionOptions, controller.signal)).resolves.toBeNull();

    installWebAuthnMock({
      get: () => Promise.reject(new DOMException('Bad RP', 'SecurityError')),
    });
    const rejection: unknown = await performImmediatePasskeyAssertion(sampleAssertionOptions, controller.signal).catch(
      (error: unknown) => error,
    );
    expect(isWebAuthnCeremonyError(rejection) && rejection.reason).toBe('security');

    controller.abort();
    const abortedGet = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>();
    installWebAuthnMock({ get: abortedGet });
    await expect(performImmediatePasskeyAssertion(sampleAssertionOptions, controller.signal)).resolves.toBeNull();
    expect(abortedGet).not.toHaveBeenCalled();
  });

  const sampleCreationOptions = JSON.stringify({
    publicKey: {
      challenge: 'AQID',
      rp: { id: 'localhost', name: 'Memoh' },
      user: { id: 'AQID', name: 'ada@example.com', displayName: 'Ada' },
      pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
    },
  });

  it('performs Conditional Creation registration and propagates SecurityError', async () => {
    const controller = new AbortController();
    const createMock = vi
      .fn<(opts?: CredentialCreationOptions) => Promise<Credential | null>>()
      .mockResolvedValue(new MockPublicKeyCredential('cred-cond-reg', 'attestation'));
    installWebAuthnMock({ create: createMock });

    const serialized = await performConditionalPasskeyRegistration(sampleCreationOptions, controller.signal);
    expect(createMock).toHaveBeenCalledOnce();
    const callArg = createMock.mock.calls[0]?.[0];
    expect(callArg ? Reflect.get(callArg, 'mediation') : undefined).toBe('conditional');
    expect(callArg?.signal).toBe(controller.signal);

    const parsed: unknown = JSON.parse(serialized ?? '{}');
    expect(parsed).toMatchObject({
      id: 'cred-cond-reg',
      response: { transports: ['internal', 'hybrid'] },
    });

    installWebAuthnMock({ create: () => Promise.resolve(null) });
    await expect(performConditionalPasskeyRegistration(sampleCreationOptions)).resolves.toBeNull();

    installWebAuthnMock({
      create: () => Promise.reject(new DOMException('bad rp', 'SecurityError')),
    });
    const rejection: unknown = await performConditionalPasskeyRegistration(sampleCreationOptions).catch(
      (error: unknown) => error,
    );
    expect(isWebAuthnCeremonyError(rejection) && rejection.reason).toBe('security');
  });

  it.each([
    new DOMException('dismissed', 'NotAllowedError'),
    new DOMException('aborted', 'AbortError'),
    new DOMException('unsupported', 'NotSupportedError'),
    new DOMException('already exists', 'InvalidStateError'),
    new TypeError('conditional mediation unsupported'),
  ])('silences %s during Conditional Creation registration', async (silentError) => {
    installWebAuthnMock({ create: () => Promise.reject(silentError) });
    await expect(performConditionalPasskeyRegistration(sampleCreationOptions)).resolves.toBeNull();
  });

  it('invokes WebAuthn Signal API helpers with W3C parameter names and never throws', async () => {
    // Safe no-op outside browser WebAuthn environments.
    await expect(signalUnknownPasskeyCredential('example.com', 'cred-1')).resolves.toBeUndefined();
    await expect(signalAllAcceptedPasskeyCredentials('example.com', 'user-1', ['cred-1'])).resolves.toBeUndefined();
    await expect(
      signalCurrentPasskeyUserDetails('example.com', 'user-1', 'ada@example.com', 'Ada'),
    ).resolves.toBeUndefined();

    const unknownMock = vi.fn<(opts: { rpId: string; credentialId: string }) => Promise<void>>().mockResolvedValue();
    const allAcceptedMock = vi
      .fn<(opts: { rpId: string; userId: string; allAcceptedCredentialIds: string[] }) => Promise<void>>()
      .mockResolvedValue();
    const currentUserMock = vi
      .fn<(opts: { rpId: string; userId: string; name: string; displayName: string }) => Promise<void>>()
      .mockResolvedValue();

    installWebAuthnMock({
      signalUnknownCredential: unknownMock,
      signalAllAcceptedCredentials: allAcceptedMock,
      signalCurrentUserDetails: currentUserMock,
    });

    await signalUnknownPasskeyCredential(' example.com ', ' cred-deleted ');
    expect(unknownMock).toHaveBeenCalledWith({
      rpId: 'example.com',
      credentialId: 'cred-deleted',
    });

    await signalAllAcceptedPasskeyCredentials('example.com', 'user-b64url', [' cred-1 ', '', 'cred-2']);
    expect(allAcceptedMock).toHaveBeenCalledWith({
      rpId: 'example.com',
      userId: 'user-b64url',
      allAcceptedCredentialIds: ['cred-1', 'cred-2'],
    });

    // Empty accepted list is valid (clears all stale passkeys for the user).
    await signalAllAcceptedPasskeyCredentials('example.com', 'user-b64url', []);
    expect(allAcceptedMock).toHaveBeenLastCalledWith({
      rpId: 'example.com',
      userId: 'user-b64url',
      allAcceptedCredentialIds: [],
    });

    await signalCurrentPasskeyUserDetails('example.com', 'user-b64url', 'ada@example.com', 'Ada Lovelace');
    expect(currentUserMock).toHaveBeenCalledWith({
      rpId: 'example.com',
      userId: 'user-b64url',
      name: 'ada@example.com',
      displayName: 'Ada Lovelace',
    });

    // Blank displayName falls back to name.
    await signalCurrentPasskeyUserDetails('example.com', 'user-b64url', 'ada@example.com', '   ');
    expect(currentUserMock).toHaveBeenLastCalledWith({
      rpId: 'example.com',
      userId: 'user-b64url',
      name: 'ada@example.com',
      displayName: 'ada@example.com',
    });

    // Rejections and synchronous throws are swallowed silently.
    installWebAuthnMock({
      signalUnknownCredential: () => Promise.reject(new DOMException('invalid rp', 'SecurityError')),
      signalAllAcceptedCredentials: () => {
        throw new TypeError('invalid base64url');
      },
      signalCurrentUserDetails: () => Promise.reject(new TypeError('rejected')),
    });
    await expect(signalUnknownPasskeyCredential('example.com', 'cred-1')).resolves.toBeUndefined();
    await expect(signalAllAcceptedPasskeyCredentials('example.com', 'user-1', ['cred-1'])).resolves.toBeUndefined();
    await expect(
      signalCurrentPasskeyUserDetails('example.com', 'user-1', 'ada@example.com', 'Ada'),
    ).resolves.toBeUndefined();
  });

  it('decodes TypeID user identifiers into exact 16-byte base64url WebAuthn handles and extracts assertion IDs', () => {
    // Official TypeID test vector: usr_01h455vb4pex5vsknk084sn02q -> UUID 01890a5d-ac96-774b-bcce-b302099a8057.
    expect(userIdToWebAuthnHandle('usr_01h455vb4pex5vsknk084sn02q')).toBe('AYkKXayWd0u8zrMCCZqAVw');
    expect(userIdToWebAuthnHandle('  usr_01h455vb4pex5vsknk084sn02q  ')).toBe('AYkKXayWd0u8zrMCCZqAVw');

    // Rejects empty, malformed, overflow, invalid Crockford characters, and all-zero UUIDs.
    expect(userIdToWebAuthnHandle(undefined)).toBeNull();
    expect(userIdToWebAuthnHandle('')).toBeNull();
    expect(userIdToWebAuthnHandle('usr_1')).toBeNull();
    expect(userIdToWebAuthnHandle('01890a5d-ac96-774b-bcce-b302099a8057')).toBeNull();
    expect(userIdToWebAuthnHandle('usr_00000000000000000000000000')).toBeNull();
    expect(userIdToWebAuthnHandle('usr_80000000000000000000000000')).toBeNull();
    expect(userIdToWebAuthnHandle('usr_01h455vb4pex5vsknk084sn02l')).toBeNull();
    expect(userIdToWebAuthnHandle('USR_01h455vb4pex5vsknk084sn02q')).toBeNull();

    // Assertion credential ID extraction prefers id, falls back to rawId, and ignores malformed JSON.
    expect(extractPasskeyCredentialId(JSON.stringify({ id: ' cred-abc ', rawId: 'raw-xyz' }))).toBe('cred-abc');
    expect(extractPasskeyCredentialId(JSON.stringify({ id: '', rawId: 'raw-xyz' }))).toBe('raw-xyz');
    expect(extractPasskeyCredentialId('not-json')).toBeNull();
    expect(extractPasskeyCredentialId(JSON.stringify({ type: 'public-key' }))).toBeNull();
  });
});
