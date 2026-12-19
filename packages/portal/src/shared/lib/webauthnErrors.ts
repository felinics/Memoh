/** Reads the `name` of a thrown value (DOMException, Error, or structurally similar object). */
export function webAuthnErrorName(error: unknown): string | undefined {
  if (typeof error !== 'object' || error === null) {
    return undefined;
  }
  const name: unknown = Reflect.get(error, 'name');
  return typeof name === 'string' ? name : undefined;
}

/**
 * Thrown when the user dismisses or times out the browser passkey prompt (or the browser returns no credential).
 * Callers should treat it as a silent cancellation rather than displaying an error toast.
 */
export class WebAuthnCanceledError extends Error {
  override readonly name = 'WebAuthnCanceledError';

  constructor(message = 'Passkey prompt canceled') {
    super(message);
    Object.setPrototypeOf(this, WebAuthnCanceledError.prototype);
  }
}

/**
 * Non-cancel browser WebAuthn failure classes that map to dedicated localized messages.
 * - already_registered: the authenticator already holds a credential excluded by the server (InvalidStateError).
 * - security: the page origin or relying party ID is not allowed for passkeys (SecurityError).
 * - unsupported: the authenticator or browser cannot satisfy the requested options (NotSupportedError, OperationError, ...).
 */
export type WebAuthnFailureReason = 'already_registered' | 'security' | 'unsupported';

export class WebAuthnCeremonyError extends Error {
  override readonly name = 'WebAuthnCeremonyError';
  readonly reason: WebAuthnFailureReason;

  constructor(reason: WebAuthnFailureReason, message = `Passkey ceremony failed: ${reason}`) {
    super(message);
    this.reason = reason;
    Object.setPrototypeOf(this, WebAuthnCeremonyError.prototype);
  }
}

export function isWebAuthnCanceledError(error: unknown): error is WebAuthnCanceledError {
  return error instanceof WebAuthnCanceledError || webAuthnErrorName(error) === 'WebAuthnCanceledError';
}

export function isWebAuthnCeremonyError(error: unknown): error is WebAuthnCeremonyError {
  if (error instanceof WebAuthnCeremonyError) {
    return true;
  }
  if (webAuthnErrorName(error) !== 'WebAuthnCeremonyError' || typeof error !== 'object' || error === null) {
    return false;
  }
  const reason: unknown = Reflect.get(error, 'reason');
  return reason === 'already_registered' || reason === 'security' || reason === 'unsupported';
}

/**
 * Maps raw browser WebAuthn DOMExceptions onto typed errors so UI layers can stay silent on user
 * cancellation and show precise localized copy for the remaining failure classes.
 */
export function classifyWebAuthnError(error: unknown): unknown {
  if (isWebAuthnCanceledError(error) || isWebAuthnCeremonyError(error)) {
    return error;
  }
  switch (webAuthnErrorName(error)) {
    case 'NotAllowedError':
    case 'AbortError':
      return new WebAuthnCanceledError();
    case 'InvalidStateError':
      return new WebAuthnCeremonyError('already_registered');
    case 'SecurityError':
      return new WebAuthnCeremonyError('security');
    case 'NotSupportedError':
    case 'OperationError':
    case 'ConstraintError':
    case 'UnknownError':
      return new WebAuthnCeremonyError('unsupported');
    default:
      return error;
  }
}
