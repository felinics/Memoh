/** All-zero placeholder AAGUID emitted by authenticators that do not disclose an attestation identifier. */
export const ZERO_PASSKEY_AAGUID = '00000000-0000-0000-0000-000000000000';

export type PasskeyAuthenticatorVendor =
  | 'apple'
  | 'google'
  | 'microsoft'
  | '1password'
  | 'bitwarden'
  | 'dashlane'
  | 'proton'
  | 'keeper'
  | 'nordpass'
  | 'keepassxc'
  | 'yubikey'
  | 'chrome'
  | 'other';

export interface PasskeyAuthenticatorInfo {
  readonly name: string;
  readonly vendor: PasskeyAuthenticatorVendor;
}

const COMPACT_UUID_RE = /^[0-9a-f]{32}$/;

/**
 * Curated lookup map of official WebAuthn authenticator AAGUIDs
 * sourced from the passkey-authenticator-aaguids registry and Yubico FIDO2 metadata.
 */
const PASSKEY_AUTHENTICATOR_MAP: ReadonlyMap<string, PasskeyAuthenticatorInfo> = new Map([
  // Apple iCloud Keychain / Apple Passwords
  ['fbfc3007-154e-4ecc-8c0b-6e020557d7bd', { name: 'iCloud Keychain', vendor: 'apple' }],
  ['dd4ec289-e01d-41c9-bb89-70fa845d4bf2', { name: 'iCloud Keychain (Managed)', vendor: 'apple' }],

  // Google Password Manager
  ['ea9b8d66-4d01-1d21-3ce4-b6b48cb575d4', { name: 'Google Password Manager', vendor: 'google' }],

  // Chrome / Chromium platform authenticators
  ['adce0002-35bc-c60a-648b-0b25f1f05503', { name: 'Chrome on Mac', vendor: 'chrome' }],
  ['b5397666-4885-aa6b-cebf-e52262a439a2', { name: 'Chromium Browser', vendor: 'chrome' }],

  // Microsoft Windows Hello
  ['08987058-cadc-4b81-b6e1-30de50dcbe96', { name: 'Windows Hello', vendor: 'microsoft' }],
  ['9ddd1817-af5a-4672-a2b9-3e3dd95000a9', { name: 'Windows Hello', vendor: 'microsoft' }],
  ['6028b017-b1d4-4c02-b4b3-afcdafc96bb2', { name: 'Windows Hello', vendor: 'microsoft' }],

  // Password managers
  ['bada5566-a7aa-401f-bd96-45619a55120d', { name: '1Password', vendor: '1password' }],
  ['d548826e-79b4-db40-a3d8-11116f7e8349', { name: 'Bitwarden', vendor: 'bitwarden' }],
  ['531126d6-e717-415c-9320-3d9aa6981239', { name: 'Dashlane', vendor: 'dashlane' }],
  ['50726f74-6f6e-5061-7373-50726f746f6e', { name: 'Proton Pass', vendor: 'proton' }],
  ['0ea242b4-43c4-4a1b-8b17-dd6d0b6baec6', { name: 'Keeper', vendor: 'keeper' }],
  ['b84e4048-15dc-4dd0-8640-f4f60813c8af', { name: 'NordPass', vendor: 'nordpass' }],
  ['fdb141b2-5d84-443e-8a35-4698c205a502', { name: 'KeePassXC', vendor: 'keepassxc' }],

  // Yubico YubiKey 5, Bio, and Security Key series
  ['cb69481e-8ff7-4039-93ec-0a2729a154a8', { name: 'YubiKey 5 Series', vendor: 'yubikey' }],
  ['fa2b99dc-9e39-4257-8f92-4a30d23c4118', { name: 'YubiKey 5 NFC', vendor: 'yubikey' }],
  ['ee882879-721c-4913-9775-3dfcce97072a', { name: 'YubiKey 5 Series', vendor: 'yubikey' }],
  ['2fc0579f-8113-47ea-b116-bb5a8db9202a', { name: 'YubiKey 5 NFC', vendor: 'yubikey' }],
  ['a25342c0-3cdc-4414-8e46-f4807fca511c', { name: 'YubiKey 5 NFC', vendor: 'yubikey' }],
  ['c5ef55ff-ad9a-4b9f-b580-adebafe026d0', { name: 'YubiKey 5Ci', vendor: 'yubikey' }],
  ['73bb0cd4-e502-49b8-9c6f-b59445bf720b', { name: 'YubiKey 5 FIPS Series', vendor: 'yubikey' }],
  ['d8522d9f-575b-4866-88a9-ba99fa02f35b', { name: 'YubiKey Bio Series', vendor: 'yubikey' }],
  ['f8a011f3-8c0a-4d15-8006-17111f9edc7d', { name: 'Security Key by Yubico', vendor: 'yubikey' }],
  ['b92c3f9a-c014-4056-887f-140a2501163b', { name: 'Security Key by Yubico', vendor: 'yubikey' }],
  ['6d44ba9b-f6ec-2e49-b930-0c8fe920cb73', { name: 'Security Key NFC by Yubico', vendor: 'yubikey' }],
  ['149a2021-8ef6-4133-96b8-81f8d5b7f1f5', { name: 'Security Key NFC by Yubico', vendor: 'yubikey' }],
  ['a4e9fc6d-4cbe-4758-b8ba-37598bb5bbaa', { name: 'Security Key NFC by Yubico', vendor: 'yubikey' }],

  // Other well-known passkey providers
  ['f3809540-7f14-49c1-a8b3-8f813b225541', { name: 'Enpass', vendor: 'other' }],
  ['53414d53-554e-4700-0000-000000000000', { name: 'Samsung Pass', vendor: 'other' }],
]);

function normalizeAaguid(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim().toLowerCase() ?? '';
  if (!trimmed) {
    return null;
  }
  const canonical = COMPACT_UUID_RE.test(trimmed)
    ? `${trimmed.slice(0, 8)}-${trimmed.slice(8, 12)}-${trimmed.slice(12, 16)}-${trimmed.slice(16, 20)}-${trimmed.slice(20)}`
    : trimmed;
  if (canonical === ZERO_PASSKEY_AAGUID) {
    return null;
  }
  return canonical;
}

/**
 * Resolves a passkey authenticator AAGUID to its friendly display name and vendor identifier.
 * Normalizes whitespace, casing, and compact 32-hex UUIDs, and returns null for unknown or all-zero AAGUIDs.
 */
export function lookupPasskeyAuthenticator(aaguid: string | undefined): PasskeyAuthenticatorInfo | null {
  const normalized = normalizeAaguid(aaguid);
  if (!normalized) {
    return null;
  }
  return PASSKEY_AUTHENTICATOR_MAP.get(normalized) ?? null;
}
