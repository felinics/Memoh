import { EnvironmentAvailability, parseApiError, type MemohApiError, type Workspace } from '@memoh/api-sdk';

const TENANT_ID_RE = /^tnt_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/;
const PAIRING_CODE_RE = /^[A-Z2-7]{12}$/;
const CONTROL_CHAR_RE = /[\p{Cc}\p{Cs}\u2028\u2029]/u;
const SAFE_ORIGIN_CHARS_RE = /^[A-Za-z0-9.\-:/[\]]+$/;
const HTTPS_ORIGIN_PARTS_RE = /^https:\/\/([^/]+)\/?$/i;
const IPV6_AUTHORITY_RE = /^\[([^\]]+)\](?::([0-9]+))?$/;
const IPV4_LITERAL_RE = /^[0-9.]+$/;
const CANONICAL_OCTET_RE = /^(?:0|[1-9][0-9]{0,2})$/;
const DNS_LABEL_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

const MAX_WORKSPACE_ORIGIN_LENGTH = 2048;
const MAX_TCP_PORT = 65535;
const MAX_DNS_NAME_LENGTH = 253;
const DEFAULT_HTTPS_PORT = '443';

export const MAX_WORKSPACE_NAME_LENGTH = 120;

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
 * Strips whitespace and hyphens and uppercases user input before pairing RPC submission.
 */
export function normalizePairingCode(raw: string): string {
  return raw.replaceAll(/[\s-]+/g, '').toUpperCase();
}

export function isValidPairingCode(raw: string): boolean {
  return PAIRING_CODE_RE.test(normalizePairingCode(raw));
}

export function formatPairingCode(raw: string): string {
  const code = normalizePairingCode(raw);
  if (!PAIRING_CODE_RE.test(code)) return code;
  return `${code.slice(0, 4)}-${code.slice(4, 8)}-${code.slice(8, 12)}`;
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
 * Validates and normalizes a trusted HTTPS origin ("https://host[:port]") with an
 * optional single trailing slash. Rejects credentials, non-root paths, queries,
 * fragments, non-ASCII or shell metacharacters, unspecified IP addresses,
 * non-canonical IPv4 forms, and invalid ports.
 */
export function trustedHttpsOrigin(raw: string): string | null {
  if (!raw || raw.length > MAX_WORKSPACE_ORIGIN_LENGTH || !SAFE_ORIGIN_CHARS_RE.test(raw)) {
    return null;
  }
  const match = HTTPS_ORIGIN_PARTS_RE.exec(raw);
  if (!match) return null;
  const authority = match[1] ?? '';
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
      const parsed = new URL(`https://[${addr}]`);
      if (parsed.protocol !== 'https:' || !parsed.hostname.startsWith('[') || isUnspecifiedIPv6(parsed.hostname)) {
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

  const normalized = `https://${host}${port && port !== DEFAULT_HTTPS_PORT ? `:${port}` : ''}`;
  if (!SAFE_ORIGIN_CHARS_RE.test(normalized)) return null;
  try {
    const parsed = new URL(normalized);
    if (
      parsed.protocol !== 'https:' ||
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

export function isTenantTypeId(raw: string): boolean {
  return TENANT_ID_RE.test(raw);
}

export function buildConnectCommand(origin: string | null, tenantId: string): string | null {
  if (!origin) return null;
  const safeOrigin = trustedHttpsOrigin(origin);
  if (!safeOrigin || !isTenantTypeId(tenantId)) return null;
  const serverArg = /[[\]]/.test(safeOrigin) ? `'${safeOrigin}'` : safeOrigin;
  return `memoh-client daemon connect --server ${serverArg} --team ${tenantId}`;
}

export type ConnectionState = 'online' | 'offline' | 'unknown';

export function workspaceConnectionState(workspace: Workspace): ConnectionState {
  const availability = workspace.environment?.availability;
  if (availability === EnvironmentAvailability.ONLINE) return 'online';
  if (availability === EnvironmentAvailability.OFFLINE) return 'offline';
  return 'unknown';
}

/**
 * Identifies pairing RPC errors indicating a conflict, expiry, precondition failure,
 * or missing pending request where retrying approval must be blocked until inspected.
 */
export function isPairingTerminalOrConflictError(api: MemohApiError): boolean {
  return api.kind === 'conflict' || api.kind === 'failed_precondition' || api.kind === 'not_found';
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
