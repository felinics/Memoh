import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';

export interface OAuthStartOptions {
  readonly returnTo?: string;
  readonly inviteToken?: string;
  readonly signupInviteCode?: string;
  readonly locale?: string;
}

/**
 * Builds the same-origin GET URL that starts a backend customer OAuth/OIDC authorization flow.
 * Always navigate the top-level document (window.location.assign) rather than preflighting via fetch.
 */
export function buildOAuthStartUrl(provider: string, options: OAuthStartOptions = {}): string {
  const normalized = provider.trim().toLowerCase();
  const params = new URLSearchParams();
  const safeReturnTo = sanitizeReturnTo(options.returnTo);
  if (safeReturnTo && safeReturnTo !== '/') {
    params.set('return_to', safeReturnTo);
  }
  const inviteToken = options.inviteToken?.trim();
  if (inviteToken) {
    params.set('invite_token', inviteToken);
  }
  const signupInviteCode = options.signupInviteCode?.trim();
  if (signupInviteCode) {
    params.set('signup_invite_code', signupInviteCode);
  }
  const locale = options.locale?.trim();
  if (locale) {
    params.set('locale', locale);
  }
  const query = params.toString();
  const basePath = `/auth/v1/oauth/${encodeURIComponent(normalized)}/start`;
  return query ? `${basePath}?${query}` : basePath;
}
