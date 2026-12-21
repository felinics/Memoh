import { describe, expect, it } from 'vitest';
import { ZERO_PASSKEY_AAGUID, lookupPasskeyAuthenticator } from './passkeyAaguid';

describe('passkeyAaguid', () => {
  it('resolves official platform and password-manager AAGUIDs', () => {
    expect(lookupPasskeyAuthenticator('fbfc3007-154e-4ecc-8c0b-6e020557d7bd')).toEqual({
      name: 'iCloud Keychain',
      vendor: 'apple',
    });
    expect(lookupPasskeyAuthenticator('dd4ec289-e01d-41c9-bb89-70fa845d4bf2')).toEqual({
      name: 'iCloud Keychain (Managed)',
      vendor: 'apple',
    });
    expect(lookupPasskeyAuthenticator('ea9b8d66-4d01-1d21-3ce4-b6b48cb575d4')).toEqual({
      name: 'Google Password Manager',
      vendor: 'google',
    });
    expect(lookupPasskeyAuthenticator('adce0002-35bc-c60a-648b-0b25f1f05503')).toEqual({
      name: 'Chrome on Mac',
      vendor: 'chrome',
    });
    expect(lookupPasskeyAuthenticator('08987058-cadc-4b81-b6e1-30de50dcbe96')).toEqual({
      name: 'Windows Hello',
      vendor: 'microsoft',
    });
    expect(lookupPasskeyAuthenticator('9ddd1817-af5a-4672-a2b9-3e3dd95000a9')).toEqual({
      name: 'Windows Hello',
      vendor: 'microsoft',
    });
    expect(lookupPasskeyAuthenticator('6028b017-b1d4-4c02-b4b3-afcdafc96bb2')).toEqual({
      name: 'Windows Hello',
      vendor: 'microsoft',
    });
    expect(lookupPasskeyAuthenticator('bada5566-a7aa-401f-bd96-45619a55120d')).toEqual({
      name: '1Password',
      vendor: '1password',
    });
    expect(lookupPasskeyAuthenticator('d548826e-79b4-db40-a3d8-11116f7e8349')).toEqual({
      name: 'Bitwarden',
      vendor: 'bitwarden',
    });
    expect(lookupPasskeyAuthenticator('531126d6-e717-415c-9320-3d9aa6981239')).toEqual({
      name: 'Dashlane',
      vendor: 'dashlane',
    });
    expect(lookupPasskeyAuthenticator('50726f74-6f6e-5061-7373-50726f746f6e')).toEqual({
      name: 'Proton Pass',
      vendor: 'proton',
    });
    expect(lookupPasskeyAuthenticator('0ea242b4-43c4-4a1b-8b17-dd6d0b6baec6')).toEqual({
      name: 'Keeper',
      vendor: 'keeper',
    });
    expect(lookupPasskeyAuthenticator('b84e4048-15dc-4dd0-8640-f4f60813c8af')).toEqual({
      name: 'NordPass',
      vendor: 'nordpass',
    });
    expect(lookupPasskeyAuthenticator('fdb141b2-5d84-443e-8a35-4698c205a502')).toEqual({
      name: 'KeePassXC',
      vendor: 'keepassxc',
    });
  });

  it('resolves YubiKey hardware security key AAGUIDs', () => {
    const yubikeyIds = [
      'cb69481e-8ff7-4039-93ec-0a2729a154a8',
      'ee882879-721c-4913-9775-3dfcce97072a',
      '2fc0579f-8113-47ea-b116-bb5a8db9202a',
      'c5ef55ff-ad9a-4b9f-b580-adebafe026d0',
      '73bb0cd4-e502-49b8-9c6f-b59445bf720b',
      'd8522d9f-575b-4866-88a9-ba99fa02f35b',
      'a4e9fc6d-4cbe-4758-b8ba-37598bb5bbaa',
      '149a2021-8ef6-4133-96b8-81f8d5b7f1f5',
    ];
    for (const id of yubikeyIds) {
      const info = lookupPasskeyAuthenticator(id);
      expect(info?.vendor).toBe('yubikey');
      expect(info?.name.length).toBeGreaterThan(0);
    }
  });

  it('normalizes whitespace, casing, and compact hex UUIDs', () => {
    expect(lookupPasskeyAuthenticator('  FBFC3007-154E-4ECC-8C0B-6E020557D7BD  ')).toEqual({
      name: 'iCloud Keychain',
      vendor: 'apple',
    });
    expect(lookupPasskeyAuthenticator('bada5566a7aa401fbd9645619a55120d')).toEqual({
      name: '1Password',
      vendor: '1password',
    });
  });

  it('returns null for all-zero, missing, unknown, and prototype-property inputs', () => {
    expect(lookupPasskeyAuthenticator(ZERO_PASSKEY_AAGUID)).toBeNull();
    expect(lookupPasskeyAuthenticator('00000000000000000000000000000000')).toBeNull();
    expect(lookupPasskeyAuthenticator(undefined)).toBeNull();
    expect(lookupPasskeyAuthenticator('')).toBeNull();
    expect(lookupPasskeyAuthenticator('   ')).toBeNull();
    expect(lookupPasskeyAuthenticator('11111111-2222-3333-4444-555555555555')).toBeNull();
    expect(lookupPasskeyAuthenticator('constructor')).toBeNull();
    expect(lookupPasskeyAuthenticator('toString')).toBeNull();
    expect(lookupPasskeyAuthenticator('__proto__')).toBeNull();
  });
});
