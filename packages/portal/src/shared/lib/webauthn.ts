import {
  WebAuthnCanceledError,
  classifyWebAuthnError,
  isWebAuthnCanceledError,
  isWebAuthnCeremonyError,
  webAuthnErrorName,
} from './webauthnErrors';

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

function mapCredentialDescriptor(item: RawDescriptor): PublicKeyCredentialDescriptor {
  const transports: AuthenticatorTransport[] = [];
  if (Array.isArray(item.transports)) {
    for (const rawTransport of item.transports) {
      if (typeof rawTransport !== 'string') {
        continue;
      }
      const trimmed = rawTransport.trim();
      if (trimmed.length > 0) {
        transports.push(trimmed as AuthenticatorTransport);
      }
    }
  }
  return {
    id: base64UrlToUint8Array(item.id),
    type: item.type,
    ...(transports.length > 0 ? { transports } : {}),
  };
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

export type WebAuthnClientCapabilities = Readonly<Record<string, boolean | undefined>>;

interface ImmediateCredentialRequestOptions extends CredentialRequestOptions {
  readonly uiMode?: 'immediate';
}

interface ConditionalCredentialCreationOptions extends CredentialCreationOptions {
  readonly mediation?: CredentialMediationRequirement;
}

/**
 * Queries WebAuthn Level 3 client capabilities via PublicKeyCredential.getClientCapabilities().
 * Returns an empty object when unsupported or when the browser rejects the query.
 */
export async function getWebAuthnClientCapabilities(): Promise<WebAuthnClientCapabilities> {
  if (!supportsWebAuthn()) {
    return {};
  }
  const fn: unknown = Reflect.get(window.PublicKeyCredential, 'getClientCapabilities');
  if (typeof fn !== 'function') {
    return {};
  }
  try {
    const raw: unknown = await Reflect.apply(fn, window.PublicKeyCredential, []);
    if (!isRecord(raw)) {
      return {};
    }
    const result: Record<string, boolean | undefined> = {};
    for (const [key, value] of Object.entries(raw)) {
      if (typeof value === 'boolean') {
        result[key] = value;
      }
    }
    return result;
  } catch {
    return {};
  }
}

/**
 * Checks whether the current device exposes a user-verifying platform authenticator (biometrics or device PIN).
 */
export async function isPlatformAuthenticatorAvailable(): Promise<boolean> {
  if (!supportsWebAuthn()) {
    return false;
  }
  const fn: unknown = Reflect.get(window.PublicKeyCredential, 'isUserVerifyingPlatformAuthenticatorAvailable');
  if (typeof fn !== 'function') {
    return false;
  }
  try {
    return Boolean(await Reflect.apply(fn, window.PublicKeyCredential, []));
  } catch {
    return false;
  }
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

/**
 * Checks whether the current browser advertises WebAuthn Immediate UI Mode (`immediateGet`).
 */
export async function isImmediatePasskeyAvailable(): Promise<boolean> {
  const capabilities = await getWebAuthnClientCapabilities();
  return capabilities.immediateGet === true;
}

/**
 * Checks whether the current browser advertises WebAuthn Conditional Creation (`conditionalCreate`).
 */
export async function isConditionalCreationAvailable(): Promise<boolean> {
  const capabilities = await getWebAuthnClientCapabilities();
  return capabilities.conditionalCreate === true;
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
    allowCredentials: raw.allowCredentials?.map(mapCredentialDescriptor),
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

function buildCreationRequestOptions(optionsJson: string): PublicKeyCredentialCreationOptions {
  const parsed: unknown = JSON.parse(optionsJson);
  if (!isCreationPayload(parsed)) {
    throw new Error('Invalid WebAuthn registration options');
  }
  const raw = extractCreationOptions(parsed);
  return {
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
    excludeCredentials: raw.excludeCredentials?.map(mapCredentialDescriptor),
  };
}

function serializeRegistrationCredential(credential: Credential | null): string {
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

/**
 * Starts a WebAuthn Immediate UI Mode passkey assertion (`uiMode: 'immediate'`).
 * Returns null silently when no local credential exists, the prompt is dismissed, or the request is aborted.
 */
export async function performImmediatePasskeyAssertion(
  optionsJson: string,
  signal?: AbortSignal,
): Promise<string | null> {
  if (!supportsWebAuthn() || signal?.aborted) {
    return null;
  }
  const publicKey = buildAssertionRequestOptions(optionsJson);
  const requestOptions: ImmediateCredentialRequestOptions = {
    publicKey,
    uiMode: 'immediate',
    ...(signal ? { signal } : {}),
  };
  try {
    const credential = await navigator.credentials.get(requestOptions);
    if (signal?.aborted || credential === null) {
      return null;
    }
    return serializeAssertionCredential(credential);
  } catch (err: unknown) {
    const errName = webAuthnErrorName(err);
    if (signal?.aborted || errName === 'AbortError' || errName === 'NotAllowedError') {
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
  const publicKey = buildCreationRequestOptions(optionsJson);
  const credential = await runCeremony(() => navigator.credentials.create({ publicKey }));
  return serializeRegistrationCredential(credential);
}

/**
 * Starts a WebAuthn Conditional Creation passkey registration (`mediation: 'conditional'`).
 * Returns null silently when canceled, aborted, already registered, or unsupported by the browser.
 */
export async function performConditionalPasskeyRegistration(
  optionsJson: string,
  signal?: AbortSignal,
): Promise<string | null> {
  if (!supportsWebAuthn() || typeof navigator.credentials.create !== 'function' || signal?.aborted) {
    return null;
  }
  const publicKey = buildCreationRequestOptions(optionsJson);
  const creationOptions: ConditionalCredentialCreationOptions = {
    publicKey,
    mediation: 'conditional',
    ...(signal ? { signal } : {}),
  };
  try {
    const credential = await navigator.credentials.create(creationOptions);
    if (signal?.aborted || credential === null) {
      return null;
    }
    return serializeRegistrationCredential(credential);
  } catch (err: unknown) {
    if (signal?.aborted || err instanceof TypeError) {
      return null;
    }
    const classified = classifyWebAuthnError(err);
    if (isWebAuthnCanceledError(classified)) {
      return null;
    }
    if (
      isWebAuthnCeremonyError(classified) &&
      (classified.reason === 'unsupported' || classified.reason === 'already_registered')
    ) {
      return null;
    }
    throw classified;
  }
}

/**
 * Best-effort WebAuthn Signal API notification informing the authenticator that a credential ID
 * is no longer recognized by the server. Never throws.
 */
export async function signalUnknownPasskeyCredential(rpId: string, credentialId: string): Promise<void> {
  if (!supportsWebAuthn()) {
    return;
  }
  const normalizedRpId = rpId.trim();
  const normalizedCredentialId = credentialId.trim();
  if (!normalizedRpId || !normalizedCredentialId) {
    return;
  }
  const fn: unknown = Reflect.get(window.PublicKeyCredential, 'signalUnknownCredential');
  if (typeof fn !== 'function') {
    return;
  }
  try {
    await Reflect.apply(fn, window.PublicKeyCredential, [
      {
        rpId: normalizedRpId,
        credentialId: normalizedCredentialId,
      },
    ]);
  } catch {
    // Best-effort browser synchronization; ignore unsupported or rejected signals.
  }
}

/**
 * Best-effort WebAuthn Signal API notification publishing the full list of currently accepted
 * credential IDs for the authenticated user so authenticators can prune deleted passkeys. Never throws.
 */
export async function signalAllAcceptedPasskeyCredentials(
  rpId: string,
  userId: string,
  allAcceptedCredentialIds: readonly string[],
): Promise<void> {
  if (!supportsWebAuthn()) {
    return;
  }
  const normalizedRpId = rpId.trim();
  const normalizedUserId = userId.trim();
  if (!normalizedRpId || !normalizedUserId) {
    return;
  }
  const fn: unknown = Reflect.get(window.PublicKeyCredential, 'signalAllAcceptedCredentials');
  if (typeof fn !== 'function') {
    return;
  }
  const normalizedIds = allAcceptedCredentialIds.map((id) => id.trim()).filter((id) => id.length > 0);
  try {
    await Reflect.apply(fn, window.PublicKeyCredential, [
      {
        rpId: normalizedRpId,
        userId: normalizedUserId,
        allAcceptedCredentialIds: normalizedIds,
      },
    ]);
  } catch {
    // Best-effort browser synchronization; ignore unsupported or rejected signals.
  }
}

/**
 * Best-effort WebAuthn Signal API notification syncing the authenticated user's updated username
 * and display name to passkey managers. Never throws.
 */
export async function signalCurrentPasskeyUserDetails(
  rpId: string,
  userId: string,
  name: string,
  displayName: string,
): Promise<void> {
  if (!supportsWebAuthn()) {
    return;
  }
  const normalizedRpId = rpId.trim();
  const normalizedUserId = userId.trim();
  const normalizedName = name.trim();
  const normalizedDisplayName = displayName.trim() || normalizedName;
  if (!normalizedRpId || !normalizedUserId || !normalizedName) {
    return;
  }
  const fn: unknown = Reflect.get(window.PublicKeyCredential, 'signalCurrentUserDetails');
  if (typeof fn !== 'function') {
    return;
  }
  try {
    await Reflect.apply(fn, window.PublicKeyCredential, [
      {
        rpId: normalizedRpId,
        userId: normalizedUserId,
        name: normalizedName,
        displayName: normalizedDisplayName,
      },
    ]);
  } catch {
    // Best-effort browser synchronization; ignore unsupported or rejected signals.
  }
}

const TYPEID_BASE32_ALPHABET = '0123456789abcdefghjkmnpqrstvwxyz';
const TYPEID_SUFFIX_LEN = 26;
const TYPEID_PREFIX_RE = /^[a-z](?:[a-z_]{0,61}[a-z])?$/;

const TYPEID_DECODE_MAP: ReadonlyMap<string, number> = new Map(
  Array.from(TYPEID_BASE32_ALPHABET, (char, idx) => [char, idx]),
);

/**
 * Decodes a canonical TypeID user identifier (`usr_<26-char crockford base32>`) into the
 * unpadded base64url encoding of its raw 16-byte UUID, matching the server's WebAuthn user handle byte-for-byte.
 * Returns null for empty, malformed, overflow, or all-zero identifiers.
 */
export function userIdToWebAuthnHandle(userId: string | null | undefined): string | null {
  const trimmed = userId?.trim() ?? '';
  if (!trimmed) {
    return null;
  }
  const sepIndex = trimmed.lastIndexOf('_');
  if (sepIndex <= 0) {
    return null;
  }
  const prefix = trimmed.slice(0, sepIndex);
  const suffix = trimmed.slice(sepIndex + 1);
  if (!TYPEID_PREFIX_RE.test(prefix) || suffix.length !== TYPEID_SUFFIX_LEN) {
    return null;
  }
  if ((suffix[0] ?? '') > '7') {
    return null;
  }

  const v = new Uint8Array(TYPEID_SUFFIX_LEN);
  for (let i = 0; i < TYPEID_SUFFIX_LEN; i += 1) {
    const ch = suffix[i];
    const decoded = ch !== undefined ? TYPEID_DECODE_MAP.get(ch) : undefined;
    if (decoded === undefined) {
      return null;
    }
    v[i] = decoded;
  }

  const raw = new Uint8Array(16);
  raw[0] = ((v[0] ?? 0) << 5) | (v[1] ?? 0);
  raw[1] = ((v[2] ?? 0) << 3) | ((v[3] ?? 0) >> 2);
  raw[2] = (((v[3] ?? 0) << 6) | ((v[4] ?? 0) << 1) | ((v[5] ?? 0) >> 4)) & 0xff;
  raw[3] = (((v[5] ?? 0) << 4) | ((v[6] ?? 0) >> 1)) & 0xff;
  raw[4] = (((v[6] ?? 0) << 7) | ((v[7] ?? 0) << 2) | ((v[8] ?? 0) >> 3)) & 0xff;
  raw[5] = (((v[8] ?? 0) << 5) | (v[9] ?? 0)) & 0xff;
  raw[6] = ((v[10] ?? 0) << 3) | ((v[11] ?? 0) >> 2);
  raw[7] = (((v[11] ?? 0) << 6) | ((v[12] ?? 0) << 1) | ((v[13] ?? 0) >> 4)) & 0xff;
  raw[8] = (((v[13] ?? 0) << 4) | ((v[14] ?? 0) >> 1)) & 0xff;
  raw[9] = (((v[14] ?? 0) << 7) | ((v[15] ?? 0) << 2) | ((v[16] ?? 0) >> 3)) & 0xff;
  raw[10] = (((v[16] ?? 0) << 5) | (v[17] ?? 0)) & 0xff;
  raw[11] = ((v[18] ?? 0) << 3) | ((v[19] ?? 0) >> 2);
  raw[12] = (((v[19] ?? 0) << 6) | ((v[20] ?? 0) << 1) | ((v[21] ?? 0) >> 4)) & 0xff;
  raw[13] = (((v[21] ?? 0) << 4) | ((v[22] ?? 0) >> 1)) & 0xff;
  raw[14] = (((v[22] ?? 0) << 7) | ((v[23] ?? 0) << 2) | ((v[24] ?? 0) >> 3)) & 0xff;
  raw[15] = (((v[24] ?? 0) << 5) | (v[25] ?? 0)) & 0xff;

  if (raw.every((byte) => byte === 0)) {
    return null;
  }

  return bufferToBase64Url(raw.buffer);
}

/**
 * Extracts the base64url credential ID from a serialized WebAuthn assertion JSON payload.
 * Returns null if the JSON is malformed or carries no credential ID.
 */
export function extractPasskeyCredentialId(assertionJson: string): string | null {
  try {
    const parsed: unknown = JSON.parse(assertionJson);
    if (!isRecord(parsed)) {
      return null;
    }
    const idVal = Reflect.get(parsed, 'id');
    if (typeof idVal === 'string' && idVal.trim().length > 0) {
      return idVal.trim();
    }
    const rawIdVal = Reflect.get(parsed, 'rawId');
    if (typeof rawIdVal === 'string' && rawIdVal.trim().length > 0) {
      return rawIdVal.trim();
    }
    return null;
  } catch {
    return null;
  }
}
