import { describe, expect, it } from 'vitest';
import { parseDeviceAgent } from './deviceAgent';

describe('deviceAgent', () => {
  it('parses major desktop browsers and operating systems accurately', () => {
    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36',
      ),
    ).toEqual({
      browser: 'Chrome',
      os: 'macOS',
      deviceKind: 'desktop',
      label: 'Chrome, macOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Edg/134.0.0.0',
      ),
    ).toEqual({
      browser: 'Edge',
      os: 'Windows',
      deviceKind: 'desktop',
      label: 'Edge, Windows',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 OPR/118.0.0.0',
      ),
    ).toEqual({
      browser: 'Opera',
      os: 'macOS',
      deviceKind: 'desktop',
      label: 'Opera, macOS',
    });

    expect(parseDeviceAgent('Mozilla/5.0 (X11; Linux x86_64; rv:135.0) Gecko/20100101 Firefox/135.0')).toEqual({
      browser: 'Firefox',
      os: 'Linux',
      deviceKind: 'desktop',
      label: 'Firefox, Linux',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Safari/605.1.15',
      ),
    ).toEqual({
      browser: 'Safari',
      os: 'macOS',
      deviceKind: 'desktop',
      label: 'Safari, macOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36',
      ),
    ).toEqual({
      browser: 'Chrome',
      os: 'ChromeOS',
      deviceKind: 'desktop',
      label: 'Chrome, ChromeOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Brave/134',
      ),
    ).toEqual({
      browser: 'Brave',
      os: 'macOS',
      deviceKind: 'desktop',
      label: 'Brave, macOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36 Arc/1.80.0',
      ),
    ).toEqual({
      browser: 'Arc',
      os: 'macOS',
      deviceKind: 'desktop',
      label: 'Arc, macOS',
    });
  });

  it('distinguishes iOS mobile vs tablet and Android mobile vs tablet devices', () => {
    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1',
      ),
    ).toEqual({
      browser: 'Safari',
      os: 'iOS',
      deviceKind: 'mobile',
      label: 'Safari, iOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (iPad; CPU OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.3 Mobile/15E148 Safari/604.1',
      ),
    ).toEqual({
      browser: 'Safari',
      os: 'iOS',
      deviceKind: 'tablet',
      label: 'Safari, iOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (iPhone; CPU iPhone OS 18_3 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/134.0.0.0 Mobile/15E148 Safari/604.1',
      ),
    ).toEqual({
      browser: 'Chrome',
      os: 'iOS',
      deviceKind: 'mobile',
      label: 'Chrome, iOS',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Mobile Safari/537.36',
      ),
    ).toEqual({
      browser: 'Chrome',
      os: 'Android',
      deviceKind: 'mobile',
      label: 'Chrome, Android',
    });

    expect(
      parseDeviceAgent(
        'Mozilla/5.0 (Linux; Android 15; Pixel Tablet) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36',
      ),
    ).toEqual({
      browser: 'Chrome',
      os: 'Android',
      deviceKind: 'tablet',
      label: 'Chrome, Android',
    });
  });

  it('falls back safely for partial, unknown, or empty User-Agent summaries', () => {
    expect(parseDeviceAgent('Firefox/135.0')).toEqual({
      browser: 'Firefox',
      os: null,
      deviceKind: 'unknown',
      label: 'Firefox',
    });

    expect(parseDeviceAgent('Linux x86_64')).toEqual({
      browser: null,
      os: 'Linux',
      deviceKind: 'desktop',
      label: 'Linux',
    });

    expect(parseDeviceAgent('  curl/8.7.1  ', 'sess_fallback')).toEqual({
      browser: null,
      os: null,
      deviceKind: 'unknown',
      label: 'curl/8.7.1',
    });

    expect(parseDeviceAgent('   ', '  sess_fallback  ')).toEqual({
      browser: null,
      os: null,
      deviceKind: 'unknown',
      label: 'sess_fallback',
    });

    expect(parseDeviceAgent(undefined)).toEqual({
      browser: null,
      os: null,
      deviceKind: 'unknown',
      label: '',
    });
  });
});
