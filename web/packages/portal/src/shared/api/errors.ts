import { isApiError, isApiErrorCode, parseApiError } from '@memoh/api-sdk';

export const STEP_UP_REQUIRED_CODE = 'iam.step_up_required';
export const OAUTH_LINK_REQUIRED_CODE = 'iam.oauth_link_required';

export function formatErrorMessage(error: unknown, fallback: string): string {
  if (isApiError(error)) {
    const firstViolation = error.fieldViolations[0];
    if (firstViolation?.description) {
      return `${firstViolation.field ? `${firstViolation.field}: ` : ''}${firstViolation.description}`;
    }
    return error.message || fallback;
  }
  const parsed = parseApiError(error);
  if (parsed.message) {
    return parsed.message;
  }
  if (error instanceof Error && error.message) {
    return error.message;
  }
  return fallback;
}

export function isUnauthenticatedError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return parsed.kind === 'unauthenticated';
}

export function isStepUpRequiredError(error: unknown): boolean {
  return isApiErrorCode(error, STEP_UP_REQUIRED_CODE);
}
