import { describe, expect, it } from 'vitest';
import { buildSettingsHash, buildSettingsHref, parseSettingsHash } from './settingsHash';

describe('settingsHash helpers', () => {
  const allowed = new Set(['team', 'notifications', 'account', 'appearance', 'about', 'custom']);

  it('parses settings hashes with or without leading #', () => {
    expect(parseSettingsHash('settings', allowed)).toEqual({ open: true, section: 'account' });
    expect(parseSettingsHash('#settings/', allowed)).toEqual({ open: true, section: 'account' });
    expect(parseSettingsHash('settings/team', allowed)).toEqual({ open: true, section: 'team' });
    expect(parseSettingsHash('#settings/custom/extra', allowed)).toEqual({ open: true, section: 'custom' });
  });

  it('falls back to account section for unknown sections and stays closed for unrelated hashes', () => {
    expect(parseSettingsHash('settings/unknown', allowed)).toEqual({ open: true, section: 'account' });
    expect(parseSettingsHash('', allowed)).toEqual({ open: false, section: 'account' });
    expect(parseSettingsHash('top', allowed)).toEqual({ open: false, section: 'account' });
    expect(parseSettingsHash('#settings-other', allowed)).toEqual({ open: false, section: 'account' });
  });

  it('builds consistent settings hash strings and hrefs', () => {
    expect(buildSettingsHash()).toBe('settings/account');
    expect(buildSettingsHash('team')).toBe('settings/team');
    expect(buildSettingsHref('appearance')).toBe('#settings/appearance');
  });
});
