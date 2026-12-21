import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import {
  OSS_DEEP_LINK_ANCHORS,
  inferAccountTabFromSearch,
  isOssSettingsSection,
  parseAccountSettingsSearch,
  parseAppearanceSettingsSearch,
  parseNotificationsSearch,
  parseSettingsPathname,
  parseSettingsRouteSearch,
  parseTenantSettingsSearch,
  sanitizeReturnTo,
  searchStrToRecord,
} from '@memoh/portal';
import { createMemoryHistory } from '@tanstack/react-router';
import { describe, expect, it } from 'vitest';
import { createOssRouter } from './router';

const CONTRACT_URL_RE = /want:\s*"([^"]+)"[^\n]*\/\/\s*contract-url/g;

function extractContractUrls(goTestPath: string): string[] {
  const source = readFileSync(goTestPath, 'utf8');
  const urls: string[] = [];
  for (const match of source.matchAll(CONTRACT_URL_RE)) {
    const url = match[1];
    if (url) {
      urls.push(url);
    }
  }
  return urls;
}

function isExactRouteMatch(router: ReturnType<typeof createOssRouter>, pathname: string): boolean {
  const [, rawParams, foundRoute] = router.getMatchedRoutes(pathname);
  return Boolean(foundRoute && foundRoute.id !== '__root__' && rawParams['**'] === undefined);
}

function collectDroppedParams(
  rawUrl: string,
  parserName: string,
  expected: URLSearchParams,
  actual: Record<string, unknown>,
  violations: string[],
): void {
  for (const [key, value] of expected.entries()) {
    if (actual[key] !== value) {
      violations.push(
        `${rawUrl}: ${parserName} dropped or altered "${key}" (want ${JSON.stringify(value)}, got ${JSON.stringify(actual[key])})`,
      );
    }
  }
}

describe('OSS backend URL contract against real createOssRouter', () => {
  const portalGoTestPath = resolve(import.meta.dirname, '../../../server/kernel/weburl/portal/portal_test.go');
  const contractUrls = extractContractUrls(portalGoTestPath);

  it('extracts a non-empty set of verified Go portal URL samples', () => {
    expect(contractUrls.length).toBeGreaterThan(0);
  });

  it('rejects unknown and over-nested routes in the real router as a non-vacuous negative control', () => {
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/'] }),
    });
    expect(isExactRouteMatch(router, '/does-not-exist')).toBe(false);
    expect(isExactRouteMatch(router, '/settings/account/extra')).toBe(false);
  });

  it('matches every Go-emitted OSS portal URL in createOssRouter and preserves all query params and focus anchors', () => {
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/'] }),
    });
    const violations: string[] = [];

    for (const rawUrl of contractUrls) {
      if (!rawUrl.startsWith('/') || rawUrl.startsWith('//')) {
        violations.push(`${rawUrl}: expected single-slash relative URL`);
        continue;
      }

      const parsed = new URL(rawUrl, 'https://contract.invalid');
      if (parsed.origin !== 'https://contract.invalid') {
        violations.push(`${rawUrl}: resolved to unexpected origin "${parsed.origin}"`);
        continue;
      }

      const searchRecord = searchStrToRecord(parsed.search);
      const [, rawParams, foundRoute] = router.getMatchedRoutes(parsed.pathname);
      if (!foundRoute || foundRoute.id === '__root__' || rawParams['**'] !== undefined) {
        violations.push(`${rawUrl}: no exact OSS route matched pathname "${parsed.pathname}"`);
        continue;
      }

      const matches = router.matchRoutes(parsed.pathname, searchRecord);
      const leafMatch = matches.at(-1);
      if (
        !leafMatch ||
        matches.length <= 1 ||
        leafMatch.routeId !== foundRoute.id ||
        matches.some((match) => match.status === 'notFound' || Boolean(match.searchError) || Boolean(match.paramsError))
      ) {
        violations.push(`${rawUrl}: router.matchRoutes failed or marked notFound`);
        continue;
      }

      if (leafMatch.routeId.endsWith('/settings/$section')) {
        const section = rawParams.section ?? '';
        if (!isOssSettingsSection(section)) {
          violations.push(`${rawUrl}: unknown OSS settings section "${section}"`);
        }
      }

      if (leafMatch.routeId.includes('/teams/invites/$token') && !rawParams.token) {
        violations.push(`${rawUrl}: missing dynamic invite token param`);
      }

      const settingsPath = parseSettingsPathname(parsed.pathname);
      if (settingsPath.isSettingsRoute) {
        collectDroppedParams(
          rawUrl,
          'parseSettingsRouteSearch',
          parsed.searchParams,
          parseSettingsRouteSearch(searchRecord),
          violations,
        );
        collectDroppedParams(
          rawUrl,
          'router validateSearch',
          parsed.searchParams,
          (leafMatch.search ?? {}) as Record<string, unknown>,
          violations,
        );

        if (settingsPath.section === 'account') {
          collectDroppedParams(
            rawUrl,
            'parseAccountSettingsSearch',
            parsed.searchParams,
            parseAccountSettingsSearch(searchRecord) as Record<string, unknown>,
            violations,
          );
        } else if (settingsPath.section === 'team') {
          collectDroppedParams(
            rawUrl,
            'parseTenantSettingsSearch',
            parsed.searchParams,
            parseTenantSettingsSearch(searchRecord) as Record<string, unknown>,
            violations,
          );
        } else if (settingsPath.section === 'notifications') {
          collectDroppedParams(
            rawUrl,
            'parseNotificationsSearch',
            parsed.searchParams,
            parseNotificationsSearch(searchRecord) as Record<string, unknown>,
            violations,
          );
        } else if (settingsPath.section === 'appearance') {
          collectDroppedParams(
            rawUrl,
            'parseAppearanceSettingsSearch',
            parsed.searchParams,
            parseAppearanceSettingsSearch(searchRecord) as Record<string, unknown>,
            violations,
          );
        }
      }

      if (parsed.pathname === '/notifications') {
        collectDroppedParams(
          rawUrl,
          'parseNotificationsSearch',
          parsed.searchParams,
          parseNotificationsSearch(searchRecord) as Record<string, unknown>,
          violations,
        );
      }

      const returnTo = parsed.searchParams.get('return_to');
      if (returnTo !== null) {
        if (sanitizeReturnTo(returnTo) !== returnTo) {
          violations.push(`${rawUrl}: sanitizeReturnTo altered or rejected return_to="${returnTo}"`);
        }
        const returnToUrl = new URL(returnTo, 'https://contract.invalid');
        if (!isExactRouteMatch(router, returnToUrl.pathname)) {
          violations.push(`${rawUrl}: return_to target "${returnTo}" does not match an OSS route`);
        }
      }

      const focus = parsed.searchParams.get('focus');
      if (focus !== null && !(OSS_DEEP_LINK_ANCHORS as readonly string[]).includes(focus)) {
        violations.push(`${rawUrl}: unknown OSS focus anchor "${focus}"`);
      }

      const hashAnchor = parsed.hash.replace(/^#/, '').trim();
      if (hashAnchor) {
        if (!(OSS_DEEP_LINK_ANCHORS as readonly string[]).includes(hashAnchor)) {
          violations.push(`${rawUrl}: unknown OSS hash anchor "${hashAnchor}"`);
        }
        if (settingsPath.isSettingsRoute && settingsPath.section === 'account') {
          const inferredTab = inferAccountTabFromSearch(parseAccountSettingsSearch(searchRecord), hashAnchor);
          if (hashAnchor.startsWith('account.security.') && inferredTab !== 'security') {
            violations.push(
              `${rawUrl}: hash anchor "${hashAnchor}" did not resolve to account security tab (got "${inferredTab}")`,
            );
          } else if (hashAnchor === 'account.tokens' && inferredTab !== 'tokens') {
            violations.push(
              `${rawUrl}: hash anchor "${hashAnchor}" did not resolve to account tokens tab (got "${inferredTab}")`,
            );
          }
        }
      }
    }

    expect(violations).toEqual([]);
  });
});
