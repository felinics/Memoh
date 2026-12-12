import { isApiError, isApiErrorCode, parseApiError } from '@memoh/api-sdk';

export const STEP_UP_REQUIRED_CODE = 'iam.step_up_required';
export const OAUTH_LINK_REQUIRED_CODE = 'iam.oauth_link_required';
export const SIGNUP_TICKET_INVALID_CODE = 'iam.signup_ticket_invalid';
export const LEGAL_ACCEPTANCE_REQUIRED_CODE = 'iam.legal_acceptance_required';
export const EMAIL_TAKEN_CODE = 'iam.email_taken';
export const ADMISSION_DENIED_CODE = 'iam.admission_denied';
export const SIGNUP_INVITATION_INVALID_CODE = 'iam.signup_invitation_invalid';
export const TEAM_INVITATION_NOT_FOUND_CODE = 'iam.team_invitation_not_found';
export const TEAM_INVITE_SIGNUP_DISABLED_CODE = 'iam.team_invite_signup_disabled';
export const TEAM_SLUG_TAKEN_CODE = 'iam.team_slug_taken';

const SIGNUP_ADMISSION_CODES = new Set([
  ADMISSION_DENIED_CODE,
  SIGNUP_INVITATION_INVALID_CODE,
  TEAM_INVITATION_NOT_FOUND_CODE,
  TEAM_INVITE_SIGNUP_DISABLED_CODE,
]);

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

export function isSignupTicketInvalidError(error: unknown): boolean {
  if (isApiErrorCode(error, SIGNUP_TICKET_INVALID_CODE)) {
    return true;
  }
  const parsed = parseApiError(error);
  return parsed.code === SIGNUP_TICKET_INVALID_CODE || parsed.kind === 'unauthenticated' || parsed.kind === 'not_found';
}

export function isLegalAcceptanceRequiredError(error: unknown): boolean {
  if (isApiErrorCode(error, LEGAL_ACCEPTANCE_REQUIRED_CODE)) {
    return true;
  }
  const parsed = parseApiError(error);
  return parsed.code === LEGAL_ACCEPTANCE_REQUIRED_CODE;
}

export function isEmailTakenError(error: unknown): boolean {
  if (isApiErrorCode(error, EMAIL_TAKEN_CODE)) {
    return true;
  }
  const parsed = parseApiError(error);
  return parsed.code === EMAIL_TAKEN_CODE || parsed.kind === 'conflict';
}

export function isTeamSlugTakenError(error: unknown): boolean {
  if (isApiErrorCode(error, TEAM_SLUG_TAKEN_CODE)) {
    return true;
  }
  const parsed = parseApiError(error);
  return parsed.code === TEAM_SLUG_TAKEN_CODE;
}

export function isSignupAdmissionError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return SIGNUP_ADMISSION_CODES.has(parsed.code);
}

export function isTransientLoadError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return (
    parsed.kind === 'network' || parsed.kind === 'timeout' || parsed.kind === 'dependency' || parsed.kind === 'internal'
  );
}
