import { isRecord } from './browser'
import { WebAuthnCanceledError, classifyWebAuthnError } from './webauthnErrors'

function base64UrlToUint8Array(value: string): Uint8Array<ArrayBuffer> {
  const padded = value.replaceAll('-', '+').replaceAll('_', '/') + '='.repeat((4 - (value.length % 4)) % 4)
  const binary = atob(padded)
  const bytes = new Uint8Array(new ArrayBuffer(binary.length))
  for (let i = 0; i < binary.length; i += 1) {
    bytes[i] = binary.charCodeAt(i)
  }
  return bytes
}

function bufferToBase64Url(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer)
  let binary = ''
  for (const byte of bytes) {
    binary += String.fromCharCode(byte)
  }
  return btoa(binary).replaceAll('+', '-').replaceAll('/', '_').replaceAll('=', '')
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

function mapCredentialDescriptor(item: RawDescriptor): PublicKeyCredentialDescriptor {
  const transports: AuthenticatorTransport[] = []
  if (Array.isArray(item.transports)) {
    for (const rawTransport of item.transports) {
      if (typeof rawTransport !== 'string') {
        continue
      }
      const trimmed = rawTransport.trim()
      if (trimmed.length > 0) {
        transports.push(trimmed as AuthenticatorTransport)
      }
    }
  }
  return {
    id: base64UrlToUint8Array(item.id),
    type: item.type,
    ...(transports.length > 0 ? { transports } : {}),
  }
}

function extractRequestOptions(parsed: RawRequestPayload): RawRequestOptions {
  if (parsed.publicKey) {
    return parsed.publicKey
  }
  if (!parsed.challenge) {
    throw new Error('Missing WebAuthn assertion challenge')
  }
  return {
    challenge: parsed.challenge,
    rpId: parsed.rpId,
    timeout: parsed.timeout,
    userVerification: parsed.userVerification,
    allowCredentials: parsed.allowCredentials,
  }
}

export function supportsWebAuthn(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.PublicKeyCredential === 'function' &&
    typeof navigator !== 'undefined' &&
    typeof navigator.credentials?.get === 'function'
  )
}

function isRequestPayload(value: unknown): value is RawRequestPayload {
  return isRecord(value)
}

function isAssertionResponse(response: AuthenticatorResponse): response is AuthenticatorAssertionResponse {
  return 'authenticatorData' in response && 'signature' in response
}

async function runCeremony<T>(ceremony: () => Promise<T>): Promise<T> {
  try {
    return await ceremony()
  } catch (error: unknown) {
    throw classifyWebAuthnError(error)
  }
}

function buildAssertionRequestOptions(optionsJson: string): PublicKeyCredentialRequestOptions {
  const parsed: unknown = JSON.parse(optionsJson)
  if (!isRequestPayload(parsed)) {
    throw new Error('Invalid WebAuthn assertion options')
  }
  const raw = extractRequestOptions(parsed)
  return {
    challenge: base64UrlToUint8Array(raw.challenge),
    rpId: raw.rpId,
    timeout: raw.timeout,
    userVerification: raw.userVerification,
    allowCredentials: raw.allowCredentials?.map(mapCredentialDescriptor),
  }
}

function serializeAssertionCredential(credential: Credential | null): string {
  if (!(credential instanceof PublicKeyCredential) || !isAssertionResponse(credential.response)) {
    throw new WebAuthnCanceledError('Passkey assertion returned no credential')
  }
  const { response } = credential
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
  })
}

/**
 * Converts server-issued WebAuthn assertion options JSON into a browser navigator.credentials.get() call
 * and serializes the resulting assertion back to the standard JSON payload expected by the backend.
 */
export async function performPasskeyAssertion(optionsJson: string): Promise<string> {
  const publicKey = buildAssertionRequestOptions(optionsJson)
  const credential = await runCeremony(() => navigator.credentials.get({ publicKey }))
  return serializeAssertionCredential(credential)
}
