const MAX_RETURN_TO_LEN = 2048;
const BLOCKED_PREFIXES = ['/login', '/signup', '/auth/', '/memoh.'];

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

/**
 * Validates and normalizes post-login relative return paths, blocking external redirects,
 * protocol-relative URLs, backslashes, control characters, and encoded path traversal.
 */
export function sanitizeReturnTo(raw: string | null | undefined): string {
  if (!raw) return '/';
  const trimmed = raw.trim();
  if (!trimmed || trimmed.length > MAX_RETURN_TO_LEN || hasControlChars(trimmed)) {
    return '/';
  }
  if (!trimmed.startsWith('/') || trimmed.startsWith('//') || trimmed.startsWith('/\\')) {
    return '/';
  }
  if (trimmed.includes('\\')) {
    return '/';
  }

  let parsed: URL;
  try {
    parsed = new URL(trimmed, 'http://memoh.local');
  } catch {
    return '/';
  }
  if (parsed.origin !== 'http://memoh.local') {
    return '/';
  }

  let decodedPath = parsed.pathname;
  try {
    decodedPath = decodeURIComponent(parsed.pathname);
  } catch {
    return '/';
  }
  if (decodedPath.startsWith('//') || decodedPath.includes('\\') || hasControlChars(decodedPath)) {
    return '/';
  }
  const lower = decodedPath.toLowerCase();
  if (BLOCKED_PREFIXES.some((prefix) => lower === prefix || lower.startsWith(prefix))) {
    return '/';
  }
  const normalized = `${parsed.pathname}${parsed.search}${parsed.hash}`;
  return normalized || '/';
}
