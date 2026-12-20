export const CAPTCHA_PROVIDER_HEADER = 'X-Memoh-Captcha-Provider';
export const CAPTCHA_TOKEN_HEADER = 'X-Memoh-Captcha-Token';

export type CaptchaTheme = 'light' | 'dark' | 'auto';

export interface CaptchaProviderDescriptor {
  readonly provider: string;
  readonly siteKey: string;
  readonly scriptOrigin?: string;
}

export interface CaptchaConfigView {
  readonly providers: readonly CaptchaProviderDescriptor[];
  readonly protectedProcedures: Readonly<Record<string, string>>;
}

export interface CaptchaProof {
  readonly provider: string;
  readonly token: string;
}

export interface CaptchaExecuteOptions {
  readonly siteKey: string;
  readonly action: string;
  readonly scriptOrigin?: string;
  readonly container?: HTMLElement | null;
  readonly theme?: CaptchaTheme;
  readonly language?: string;
  readonly signal?: AbortSignal;
  readonly timeoutMs?: number;
  readonly onInteractiveStart?: () => void;
  readonly onInteractiveEnd?: () => void;
}

export interface CaptchaAdapter {
  readonly id: string;
  execute(options: CaptchaExecuteOptions): Promise<CaptchaProof>;
  reset?(): void;
  dispose?(): void;
}

export type CaptchaAdapterRegistry = Readonly<Record<string, CaptchaAdapter>>;

export class CaptchaLoadError extends Error {
  override readonly name = 'CaptchaLoadError';
  readonly provider: string;

  constructor(provider: string, message = `Failed to load captcha provider: ${provider}`, options?: ErrorOptions) {
    super(message, options);
    this.provider = provider;
    Object.setPrototypeOf(this, CaptchaLoadError.prototype);
  }
}

export class CaptchaExecutionError extends Error {
  override readonly name = 'CaptchaExecutionError';
  readonly provider: string;

  constructor(
    provider: string,
    message = `Captcha verification failed for provider: ${provider}`,
    options?: ErrorOptions,
  ) {
    super(message, options);
    this.provider = provider;
    Object.setPrototypeOf(this, CaptchaExecutionError.prototype);
  }
}

/**
 * Thrown when the user manually closes or dismisses an interactive captcha verification dialog.
 * Callers should silently ignore this error via isUserCanceledError(error) rather than displaying a toast.
 */
export class CaptchaCanceledError extends Error {
  override readonly name = 'CaptchaCanceledError';

  constructor(message = 'Captcha verification canceled') {
    super(message);
    Object.setPrototypeOf(this, CaptchaCanceledError.prototype);
  }
}

export function isCaptchaCanceledError(error: unknown): error is CaptchaCanceledError {
  if (error instanceof CaptchaCanceledError) {
    return true;
  }
  return (
    typeof error === 'object' &&
    error !== null &&
    (error as { readonly name?: unknown }).name === 'CaptchaCanceledError'
  );
}

export function createAbortError(message = 'Captcha verification aborted'): Error {
  if (typeof DOMException !== 'undefined') {
    return new DOMException(message, 'AbortError');
  }
  const error = new Error(message);
  error.name = 'AbortError';
  return error;
}

export function isAbortLikeError(error: unknown): boolean {
  if (typeof DOMException !== 'undefined' && error instanceof DOMException && error.name === 'AbortError') {
    return true;
  }
  return error instanceof Error && error.name === 'AbortError';
}
