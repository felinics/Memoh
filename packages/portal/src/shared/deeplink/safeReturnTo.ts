const MAX_RETURN_TO_LEN = 2048;
const SENTINEL_ORIGIN = 'http://memoh.local';
const BLOCKED_SEGMENT_PREFIXES = ['/login', '/logout', '/signup', '/auth'] as const;
const BLOCKED_RAW_PREFIXES = ['/memoh.'] as const;

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

function isBlockedAuthLoopPath(decodedPath: string): boolean {
  const lower = decodedPath.toLowerCase();
  if (BLOCKED_SEGMENT_PREFIXES.some((prefix) => lower === prefix || lower.startsWith(`${prefix}/`))) {
    return true;
  }
  return BLOCKED_RAW_PREFIXES.some((prefix) => lower.startsWith(prefix));
}

function parseSafeRelativeUrl(raw: string | null | undefined): string | null {
  if (!raw || raw.length > MAX_RETURN_TO_LEN || hasControlChars(raw)) {
    return null;
  }
  const trimmed = raw.trim();
  if (!trimmed) {
    return null;
  }
  if (!trimmed.startsWith('/') || trimmed.startsWith('//') || trimmed.startsWith('/\\')) {
    return null;
  }
  if (trimmed.includes('\\')) {
    return null;
  }

  let parsed: URL;
  try {
    parsed = new URL(trimmed, SENTINEL_ORIGIN);
  } catch {
    return null;
  }
  if (parsed.origin !== SENTINEL_ORIGIN || parsed.username !== '' || parsed.password !== '') {
    return null;
  }
  if (!parsed.pathname.startsWith('/') || parsed.pathname.startsWith('//')) {
    return null;
  }

  let decodedPath: string;
  try {
    decodedPath = decodeURIComponent(parsed.pathname);
  } catch {
    return null;
  }
  if (!decodedPath.startsWith('/') || decodedPath.startsWith('//') || decodedPath.includes('\\')) {
    return null;
  }
  if (hasControlChars(decodedPath) || hasControlChars(parsed.search) || hasControlChars(parsed.hash)) {
    return null;
  }
  if (isBlockedAuthLoopPath(decodedPath)) {
    return null;
  }

  const normalized = `${parsed.pathname}${parsed.search}${parsed.hash}`;
  if (normalized.length > MAX_RETURN_TO_LEN) {
    return null;
  }
  return normalized || '/';
}

/**
 * Validates and normalizes post-login relative return paths using the standard URL parser.
 * Requires a single leading slash on the exact same origin, rejects protocol-relative paths,
 * backslashes, authority userinfo, control characters, invalid percent escapes, and auth-loop
 * prefixes, and fails closed to '/'.
 */
export function sanitizeReturnTo(raw: string | null | undefined): string {
  return parseSafeRelativeUrl(raw) ?? '/';
}

/**
 * Validates a relative in-app action path (such as a notification target), returning null
 * when empty or rejected so callers do not render a fallback link for untrusted targets.
 */
export function sanitizeActionPath(raw: string | null | undefined): string | null {
  return parseSafeRelativeUrl(raw);
}
