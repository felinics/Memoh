export interface LegalDocumentDescriptor {
  readonly type: string;
  readonly version: string;
  readonly url: string;
}

export interface AcceptedLegalAgreementPayload {
  readonly type: string;
  readonly version: string;
}

function hasAsciiControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

/**
 * Validates that a server-supplied legal document URL uses an explicit http(s) scheme
 * or a clean same-origin relative path, blocking javascript:/data:/protocol-relative URLs.
 */
export function isSafeLegalDocumentUrl(raw: string | null | undefined): boolean {
  if (!raw) return false;
  const trimmed = raw.trim();
  if (!trimmed || hasAsciiControlChars(trimmed) || trimmed.includes('\\')) {
    return false;
  }
  if (trimmed.startsWith('/')) {
    if (trimmed.startsWith('//')) {
      return false;
    }
    try {
      const parsed = new URL(trimmed, 'https://memoh.local');
      return parsed.origin === 'https://memoh.local';
    } catch {
      return false;
    }
  }
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:';
  } catch {
    return false;
  }
}

/**
 * Maps a neutral snake_case legal document type identifier to its localized display label,
 * falling back to a readable title-cased string for custom self-hosted document types.
 */
export function resolveLegalDocumentLabel(
  documentType: string,
  localizedLabels: Readonly<Record<string, string>>,
): string {
  const normalized = documentType.trim().toLowerCase();
  if (normalized && Object.hasOwn(localizedLabels, normalized)) {
    const label = localizedLabels[normalized];
    if (label && label.trim().length > 0) {
      return label;
    }
  }
  const words = normalized
    .split(/[_-]+/)
    .map((part) => part.trim())
    .filter(Boolean)
    .map((part) => `${part.slice(0, 1).toUpperCase()}${part.slice(1)}`);
  return words.length > 0 ? words.join(' ') : 'Legal Document';
}

export function toAcceptedAgreements(
  documents: readonly LegalDocumentDescriptor[],
): readonly AcceptedLegalAgreementPayload[] {
  return documents.map((doc) => ({
    type: doc.type,
    version: doc.version,
  }));
}

export function buildLegalAgreementsSignature(documents: readonly LegalDocumentDescriptor[]): string {
  return documents.map((doc) => `${doc.type}@${doc.version}`).join('|');
}
