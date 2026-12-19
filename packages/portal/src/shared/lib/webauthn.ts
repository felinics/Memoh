import { WebAuthnCanceledError, classifyWebAuthnError, webAuthnErrorName } from './webauthnErrors';

function base64UrlToUint8Array(value: string): Uint8Array<ArrayBuffer> {
  const padded = value.replaceAll('-', '+').replaceAll('_', '/') + '='.repeat((4 - (value.length % 4)) % 4);
  const binary = atob(padded);
  const bytes = new Uint8Array(new ArrayBuffer(binary.length));
  for (let i = 0; i < binary.length; i += 1) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes;
}

function bufferToBase64Url(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  let binary = '';
  for (const byte of bytes) {
    binary += String.fromCharCode(byte);
  }
  return btoa(binary).replaceAll('+', '-').replaceAll('/', '_').replaceAll('=', '');
}

interface RawDescriptor {
  readonly id: string;
  readonly type: PublicKeyCredentialType;
  readonly transports?: AuthenticatorTransport[];
}

interface RawRequestOptions {
  readonly challenge: string;
  readonly rpId?: string;
  readonly timeout?: number;
  readonly userVerification?: UserVerificationRequirement;
  readonly allowCredentials?: readonly RawDescriptor[];
}

interface RawRequestPayload {
  readonly publicKey?: RawRequestOptions;
  readonly challenge?: string;
  readonly rpId?: string;
  readonly timeout?: number;
  readonly userVerification?: UserVerificationRequirement;
  readonly allowCredentials?: readonly RawDescriptor[];
}

interface RawCreationOptions {
  readonly challenge: string;
  readonly rp: PublicKeyCredentialRpEntity;
  readonly user: {
    readonly id: string;
    readonly name: string;
    readonly displayName: string;
  };
  readonly pubKeyCredParams: PublicKeyCredentialParameters[];
  readonly timeout?: number;
  readonly attestation?: AttestationConveyancePreference;
  readonly authenticatorSelection?: AuthenticatorSelectionCriteria;
  readonly excludeCredentials?: readonly RawDescriptor[];
}

interface RawCreationPayload {
  readonly publicKey?: RawCreationOptions;
  readonly challenge?: string;
  readonly rp?: PublicKeyCredentialRpEntity;
  readonly user?: RawCreationOptions['user'];
  readonly pubKeyCredParams?: PublicKeyCredentialParameters[];
  readonly timeout?: number;
  readonly attestation?: AttestationConveyancePreference;
  readonly authenticatorSelection?: AuthenticatorSelectionCriteria;
  readonly excludeCredentials?: readonly RawDescriptor[];
}

function extractRequestOptions(parsed: RawRequestPayload): RawRequestOptions {
  if (parsed.publicKey) {
    return parsed.publicKey;
  }
  if (!parsed.challenge) {
    throw new Error('Missing WebAuthn assertion challenge');
  }
  return {
    challenge: parsed.challenge,
    rpId: parsed.rpId,
    timeout: parsed.timeout,
    userVerification: parsed.userVerification,
    allowCredentials: parsed.allowCredentials,
  };
}

function extractCreationOptions(parsed: RawCreationPayload): RawCreationOptions {
  if (parsed.publicKey) {
    return parsed.publicKey;
  }
  if (!parsed.challenge || !parsed.rp || !parsed.user || !parsed.pubKeyCredParams) {
    throw new Error('Missing WebAuthn registration options');
  }
  return {
    challenge: parsed.challenge,
    rp: parsed.rp,
    user: parsed.user,
    pubKeyCredParams: parsed.pubKeyCredParams,
    timeout: parsed.timeout,
    attestation: parsed.attestation,
    authenticatorSelection: parsed.authenticatorSelection,
    excludeCredentials: parsed.excludeCredentials,
  };
}

export function supportsWebAuthn(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.PublicKeyCredential === 'function' &&
    typeof navigator !== 'undefined' &&
    typeof navigator.credentials?.get === 'function'
  );
}

/**
 * Checks whether the current browser supports WebAuthn Conditional UI (passkey autofill).
 */
export async function isConditionalMediationAvailable(): Promise<boolean> {
  if (!supportsWebAuthn()) {
    return false;
  }
  if (typeof window.PublicKeyCredential.isConditionalMediationAvailable !== 'function') {
    return false;
  }
  try {
    return await window.PublicKeyCredential.isConditionalMediationAvailable();
  } catch {
    return false;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

function isRequestPayload(value: unknown): value is RawRequestPayload {
  return isRecord(value);
}

function isCreationPayload(value: unknown): value is RawCreationPayload {
  return isRecord(value);
}

function isAssertionResponse(response: AuthenticatorResponse): response is AuthenticatorAssertionResponse {
  return 'authenticatorData' in response && 'signature' in response;
}

function isAttestationResponse(response: AuthenticatorResponse): response is AuthenticatorAttestationResponse {
  return 'attestationObject' in response;
}

function isAbortError(err: unknown): boolean {
  return webAuthnErrorName(err) === 'AbortError';
}

async function runCeremony<T>(ceremony: () => Promise<T>): Promise<T> {
  try {
    return await ceremony();
  } catch (error: unknown) {
    throw classifyWebAuthnError(error);
  }
}

function buildAssertionRequestOptions(optionsJson: string): PublicKeyCredentialRequestOptions {
  const parsed: unknown = JSON.parse(optionsJson);
  if (!isRequestPayload(parsed)) {
    throw new Error('Invalid WebAuthn assertion options');
  }
  const raw = extractRequestOptions(parsed);
  return {
    challenge: base64UrlToUint8Array(raw.challenge),
    rpId: raw.rpId,
    timeout: raw.timeout,
    userVerification: raw.userVerification,
    allowCredentials: raw.allowCredentials?.map((item) => ({
      id: base64UrlToUint8Array(item.id),
      type: item.type,
      transports: item.transports,
    })),
  };
}

function serializeAssertionCredential(credential: Credential | null): string {
  if (!(credential instanceof PublicKeyCredential) || !isAssertionResponse(credential.response)) {
    throw new WebAuthnCanceledError('Passkey assertion returned no credential');
  }
  const { response } = credential;
  return JSON.stringify({
    id: credential.id,
    rawId: bufferToBase64Url(credential.rawId),
    type: credential.type,
    response: {
      authenticatorData: bufferToBase64Url(response.authenticatorData),
      clientDataJSON: bufferToBase64Url(response.clientDataJSON),
      signature: bufferToBase64Url(response.signature),
      userHandle: response.userHandle ? bufferToBase64Url(response.userHandle) : null,
    },
  });
}

/**
 * Converts server-issued WebAuthn assertion options JSON into a browser navigator.credentials.get() call
 * and serializes the resulting assertion back to the standard JSON payload expected by the backend.
 */
export async function performPasskeyAssertion(optionsJson: string): Promise<string> {
  const publicKey = buildAssertionRequestOptions(optionsJson);
  const credential = await runCeremony(() => navigator.credentials.get({ publicKey }));
  return serializeAssertionCredential(credential);
}

/**
 * Starts a WebAuthn Conditional UI (autofill-assisted) passkey assertion.
 * Returns null if the request is aborted or yields no credential.
 */
export async function performConditionalPasskeyAssertion(
  optionsJson: string,
  signal: AbortSignal,
): Promise<string | null> {
  if (signal.aborted) {
    return null;
  }
  const publicKey = buildAssertionRequestOptions(optionsJson);
  try {
    const credential = await navigator.credentials.get({
      publicKey,
      mediation: 'conditional',
      signal,
    });
    if (signal.aborted || credential === null) {
      return null;
    }
    return serializeAssertionCredential(credential);
  } catch (err: unknown) {
    if (signal.aborted || isAbortError(err)) {
      return null;
    }
    throw classifyWebAuthnError(err);
  }
}

/**
 * Converts server-issued WebAuthn creation options JSON into navigator.credentials.create()
 * and serializes the attestation response back to standard JSON.
 */
export async function performPasskeyRegistration(optionsJson: string): Promise<string> {
  const parsed: unknown = JSON.parse(optionsJson);
  if (!isCreationPayload(parsed)) {
    throw new Error('Invalid WebAuthn registration options');
  }
  const raw = extractCreationOptions(parsed);
  const publicKey: PublicKeyCredentialCreationOptions = {
    challenge: base64UrlToUint8Array(raw.challenge),
    rp: raw.rp,
    user: {
      id: base64UrlToUint8Array(raw.user.id),
      name: raw.user.name,
      displayName: raw.user.displayName,
    },
    pubKeyCredParams: raw.pubKeyCredParams,
    timeout: raw.timeout,
    attestation: raw.attestation,
    authenticatorSelection: raw.authenticatorSelection,
    excludeCredentials: raw.excludeCredentials?.map((item) => ({
      id: base64UrlToUint8Array(item.id),
      type: item.type,
      transports: item.transports,
    })),
  };

  const credential = await runCeremony(() => navigator.credentials.create({ publicKey }));
  if (!(credential instanceof PublicKeyCredential) || !isAttestationResponse(credential.response)) {
    throw new WebAuthnCanceledError('Passkey registration returned no credential');
  }
  const { response } = credential;
  const transports = typeof response.getTransports === 'function' ? response.getTransports() : undefined;
  return JSON.stringify({
    id: credential.id,
    rawId: bufferToBase64Url(credential.rawId),
    type: credential.type,
    response: {
      attestationObject: bufferToBase64Url(response.attestationObject),
      clientDataJSON: bufferToBase64Url(response.clientDataJSON),
      ...(transports ? { transports } : {}),
    },
  });
}
