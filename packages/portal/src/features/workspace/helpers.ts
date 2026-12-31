import { EnvironmentAvailability, parseApiError, type MemohApiError, type Workspace } from '@memoh/api-sdk';

const TENANT_ID_RE = /^tnt_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/;
const CONTROL_CHAR_RE = /[\p{Cc}\p{Cs}\u2028\u2029]/u;
const SECRET_MARKER_RE = /mc_(?:enr|wk|pat|tk)_/;
const SAFE_ORIGIN_CHARS_RE = /^[A-Za-z0-9.\-:/[\]]+$/;
const ORIGIN_PARTS_RE = /^(https?):\/\/([^/]+)\/?$/i;
const IPV6_AUTHORITY_RE = /^\[([^\]]+)\](?::([0-9]+))?$/;
const IPV4_LITERAL_RE = /^[0-9.]+$/;
const CANONICAL_OCTET_RE = /^(?:0|[1-9][0-9]{0,2})$/;
const DNS_LABEL_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

const MAX_WORKSPACE_ORIGIN_LENGTH = 2048;
const MAX_TCP_PORT = 65535;
const MAX_DNS_NAME_LENGTH = 253;
const DEFAULT_HTTP_PORT = '80';
const DEFAULT_HTTPS_PORT = '443';
const utf8Encoder = new TextEncoder();

export const MAX_WORKSPACE_NAME_LENGTH = 120;
export const MAX_WORKSPACE_WORKDIR_LENGTH = 4096;

/**
 * Reports whether a free-text workspace field contains a structured secret prefix.
 */
export function containsWorkspaceSecretMarker(raw: string): boolean {
  return SECRET_MARKER_RE.test(raw);
}

/**
 * Validates a workspace display name using the same length and control-character rules
 * enforced by the backend registration service.
 */
export function validateWorkspaceName(raw: string): { value: string; invalid: boolean } {
  const value = raw.trim();
  if (!value || Array.from(value).length > MAX_WORKSPACE_NAME_LENGTH || CONTROL_CHAR_RE.test(value)) {
    return { value, invalid: true };
  }
  return { value, invalid: false };
}

/**
 * Validates an optional workspace display name (blank is allowed; non-blank follows registration rules).
 */
export function validateOptionalWorkspaceName(raw: string): { value: string; invalid: boolean } {
  const value = raw.trim();
  if (!value) return { value: '', invalid: false };
  if (
    Array.from(value).length > MAX_WORKSPACE_NAME_LENGTH ||
    CONTROL_CHAR_RE.test(value) ||
    containsWorkspaceSecretMarker(value)
  ) {
    return { value, invalid: true };
  }
  return { value, invalid: false };
}

/**
 * Validates an optional initial working directory (blank is allowed).
 */
export function validateOptionalWorkdir(raw: string): { value: string; invalid: boolean } {
  const value = raw.trim();
  if (!value) return { value: '', invalid: false };
  if (
    utf8Encoder.encode(value).length > MAX_WORKSPACE_WORKDIR_LENGTH ||
    CONTROL_CHAR_RE.test(value) ||
    containsWorkspaceSecretMarker(value)
  ) {
    return { value, invalid: true };
  }
  return { value, invalid: false };
}

function isValidOriginPort(raw: string): boolean {
  if (!raw) return true;
  if (raw.startsWith('0') || !/^[0-9]+$/.test(raw)) return false;
  const port = Number(raw);
  return Number.isInteger(port) && port >= 1 && port <= MAX_TCP_PORT;
}

function isValidCanonicalIPv4(host: string): boolean {
  const parts = host.split('.');
  if (parts.length !== 4) return false;
  const octets: number[] = [];
  for (const part of parts) {
    if (!CANONICAL_OCTET_RE.test(part)) return false;
    const value = Number(part);
    if (value < 0 || value > 255) return false;
    octets.push(value);
  }
  return octets.some((value) => value !== 0);
}

function isValidDNSName(host: string): boolean {
  if (!host || host.length > MAX_DNS_NAME_LENGTH || host.startsWith('.') || host.endsWith('.')) {
    return false;
  }
  const labels = host.split('.');
  for (const label of labels) {
    if (!DNS_LABEL_RE.test(label)) return false;
  }
  const tld = labels[labels.length - 1] ?? '';
  return /[a-z]/.test(tld);
}

function isUnspecifiedIPv6(hostname: string): boolean {
  const bare = hostname.slice(1, -1).toLowerCase();
  if (bare === '::') return true;
  // Reject IPv4-mapped unspecified addresses (e.g. ::ffff:0.0.0.0 or ::ffff:0:0).
  const mapped = /^::ffff:([0-9a-f:.]+)$/.exec(bare);
  if (mapped) {
    const tail = mapped[1] ?? '';
    if (tail.includes('.')) {
      return tail === '0.0.0.0';
    }
    return tail
      .split(':')
      .filter((group) => group.length > 0)
      .every((group) => /^0+$/.test(group));
  }
  if (!/^[0-9a-f:]+$/.test(bare)) return false;
  return bare
    .split(':')
    .filter((group) => group.length > 0)
    .every((group) => /^0+$/.test(group));
}

/**
 * Validates and normalizes an http:// or https:// server origin ("http[s]://host[:port]")
 * with an optional single trailing slash. Supports localhost, loopback, LAN/self-hosted HTTP,
 * and HTTPS origins while rejecting credentials, paths, queries, fragments, control/shell
 * metacharacters, unspecified IPs, and invalid ports.
 */
export function normalizeServerOrigin(raw: string): string | null {
  if (!raw || raw.length > MAX_WORKSPACE_ORIGIN_LENGTH || !SAFE_ORIGIN_CHARS_RE.test(raw)) {
    return null;
  }
  const match = ORIGIN_PARTS_RE.exec(raw);
  if (!match) return null;
  const scheme = (match[1] ?? '').toLowerCase();
  const authority = match[2] ?? '';
  if (!authority || authority.endsWith(':') || authority.includes('][')) {
    return null;
  }

  let host = '';
  let port = '';
  if (authority.startsWith('[')) {
    const ipv6Match = IPV6_AUTHORITY_RE.exec(authority);
    if (!ipv6Match) return null;
    const addr = ipv6Match[1] ?? '';
    port = ipv6Match[2] ?? '';
    if (!isValidOriginPort(port) || addr.includes('%')) return null;
    try {
      const parsed = new URL(`${scheme}://[${addr}]`);
      if (parsed.protocol !== `${scheme}:` || !parsed.hostname.startsWith('[') || isUnspecifiedIPv6(parsed.hostname)) {
        return null;
      }
      host = parsed.hostname.toLowerCase();
    } catch {
      return null;
    }
  } else {
    if (authority.includes('[') || authority.includes(']')) return null;
    const colonIdx = authority.indexOf(':');
    if (colonIdx !== -1) {
      if (authority.indexOf(':', colonIdx + 1) !== -1) return null;
      host = authority.slice(0, colonIdx).toLowerCase();
      port = authority.slice(colonIdx + 1);
      if (!port || !isValidOriginPort(port)) return null;
    } else {
      host = authority.toLowerCase();
    }
    if (IPV4_LITERAL_RE.test(host)) {
      if (!isValidCanonicalIPv4(host)) return null;
    } else if (!isValidDNSName(host)) {
      return null;
    }
  }

  const defaultPort = scheme === 'http' ? DEFAULT_HTTP_PORT : DEFAULT_HTTPS_PORT;
  const normalized = `${scheme}://${host}${port && port !== defaultPort ? `:${port}` : ''}`;
  if (!SAFE_ORIGIN_CHARS_RE.test(normalized)) return null;
  try {
    const parsed = new URL(normalized);
    if (
      parsed.protocol !== `${scheme}:` ||
      parsed.username ||
      parsed.password ||
      parsed.pathname !== '/' ||
      parsed.search ||
      parsed.hash
    ) {
      return null;
    }
    return normalized;
  } catch {
    return null;
  }
}

function isLoopbackHost(hostname: string): boolean {
  if (hostname === 'localhost' || hostname === '[::1]') return true;
  if (IPV4_LITERAL_RE.test(hostname) && isValidCanonicalIPv4(hostname)) {
    return hostname.startsWith('127.');
  }
  return false;
}

/**
 * Validates and normalizes an origin accepted by native workspace pairing commands:
 * HTTPS origins, or HTTP origins strictly bound to localhost/loopback for local development.
 */
export function normalizeStrictConnectOrigin(raw: string): string | null {
  const normalized = normalizeServerOrigin(raw);
  if (!normalized) return null;
  if (normalized.startsWith('https://')) return normalized;
  try {
    const parsed = new URL(normalized);
    if (parsed.protocol === 'http:' && isLoopbackHost(parsed.hostname.toLowerCase())) {
      return normalized;
    }
    return null;
  } catch {
    return null;
  }
}

export function isTenantTypeId(raw: string): boolean {
  return TENANT_ID_RE.test(raw);
}

export type ConnectionState = 'online' | 'offline' | 'unknown';

export function workspaceConnectionState(workspace: Workspace): ConnectionState {
  const availability = workspace.environment?.availability;
  if (availability === EnvironmentAvailability.ONLINE) return 'online';
  if (availability === EnvironmentAvailability.OFFLINE) return 'offline';
  return 'unknown';
}

/**
 * Identifies transport or dependency errors where a mutation may already have committed
 * server-side and the caller must inspect state or retry delivery explicitly.
 */
export function isUncertainReply(error: unknown): { uncertain: boolean; api: MemohApiError } {
  const api = parseApiError(error);
  const uncertain =
    api.retryable ||
    api.kind === 'network' ||
    api.kind === 'timeout' ||
    api.kind === 'dependency' ||
    api.kind === 'internal' ||
    api.kind === 'canceled';
  return { uncertain, api };
}
