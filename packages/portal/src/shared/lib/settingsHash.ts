export const DEFAULT_SETTINGS_SECTION = 'account';
export const SETTINGS_HASH_PREFIX = 'settings';

export interface ParsedSettingsHash {
  readonly open: boolean;
  readonly section: string;
}

/**
 * Parses a URL hash (with or without leading '#') for the settings modal overlay.
 * Recognizes `#settings`, `#settings/`, and `#settings/<section>`.
 */
export function parseSettingsHash(hash: string, allowedSections?: ReadonlySet<string>): ParsedSettingsHash {
  const clean = hash.replace(/^#/, '').trim();
  if (clean === SETTINGS_HASH_PREFIX || clean === `${SETTINGS_HASH_PREFIX}/`) {
    return { open: true, section: DEFAULT_SETTINGS_SECTION };
  }
  if (clean.startsWith(`${SETTINGS_HASH_PREFIX}/`)) {
    const raw = clean.slice(`${SETTINGS_HASH_PREFIX}/`.length).split('/')[0]?.trim() ?? '';
    if (raw && (!allowedSections || allowedSections.has(raw))) {
      return { open: true, section: raw };
    }
    return { open: true, section: DEFAULT_SETTINGS_SECTION };
  }
  return { open: false, section: DEFAULT_SETTINGS_SECTION };
}

/**
 * Builds the bare TanStack Router hash value (without leading '#') for a settings section.
 */
export function buildSettingsHash(section = DEFAULT_SETTINGS_SECTION): string {
  const normalized = section.trim() || DEFAULT_SETTINGS_SECTION;
  return `${SETTINGS_HASH_PREFIX}/${normalized}`;
}

/**
 * Builds a '#settings/<section>' href target suitable for quick entries and links.
 */
export function buildSettingsHref(section = DEFAULT_SETTINGS_SECTION): string {
  return `#${buildSettingsHash(section)}`;
}
