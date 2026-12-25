import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale, type Locale } from '#shared/i18n';
import { extractScopeDomain } from '#shared/lib/credentialScopes';
import {
  OSS_GRANTABLE_SCOPES,
  OSS_SCOPE_CONSTRAINTS,
  OSS_SCOPE_DOMAINS,
  formatScopeDomainLabel,
  formatScopeLabel,
  lookupScopeDomainLabel,
  lookupScopeLabel,
  validateCredentialScopes,
} from './scopes';

const HAN_RE = /[\u4e00-\u9fff]/;
const JAPANESE_SCRIPT_RE = /[\u3040-\u30ff\u4e00-\u9fff]/;
const PROTOTYPE_KEYS = ['constructor', '__proto__', 'toString', 'valueOf', 'hasOwnProperty'] as const;

/**
 * Strips Go line comments (`//`) and block comments (`/* ... *\/`) while preserving string literals.
 */
function stripGoComments(source: string): string {
  let out = '';
  let i = 0;
  let state: 'code' | 'double' | 'raw' | 'line_comment' | 'block_comment' = 'code';

  while (i < source.length) {
    const ch = source[i] ?? '';
    const next = source[i + 1] ?? '';

    if (state === 'code') {
      if (ch === '/' && next === '/') {
        state = 'line_comment';
        i += 2;
        continue;
      }
      if (ch === '/' && next === '*') {
        state = 'block_comment';
        i += 2;
        continue;
      }
      if (ch === '"') {
        state = 'double';
        out += ch;
        i += 1;
        continue;
      }
      if (ch === '`') {
        state = 'raw';
        out += ch;
        i += 1;
        continue;
      }
      out += ch;
      i += 1;
      continue;
    }

    if (state === 'line_comment') {
      if (ch === '\n') {
        state = 'code';
        out += '\n';
      }
      i += 1;
      continue;
    }

    if (state === 'block_comment') {
      if (ch === '*' && next === '/') {
        state = 'code';
        i += 2;
        continue;
      }
      if (ch === '\n') {
        out += '\n';
      }
      i += 1;
      continue;
    }

    if (state === 'double') {
      out += ch;
      if (ch === '\\' && i + 1 < source.length) {
        out += next;
        i += 2;
        continue;
      }
      if (ch === '"') {
        state = 'code';
      }
      i += 1;
      continue;
    }

    // raw string literal
    out += ch;
    if (ch === '`') {
      state = 'code';
    }
    i += 1;
  }

  return out;
}

function extractBracedBody(source: string, signature: string): string {
  const start = source.indexOf(signature);
  if (start === -1) {
    throw new Error(`Could not locate: ${signature}`);
  }
  const openBrace = source.indexOf('{', start);
  if (openBrace === -1) {
    throw new Error(`Could not locate opening brace for: ${signature}`);
  }
  let depth = 0;
  for (let idx = openBrace; idx < source.length; idx += 1) {
    const ch = source[idx];
    if (ch === '{') {
      depth += 1;
    } else if (ch === '}') {
      depth -= 1;
      if (depth === 0) {
        return source.slice(openBrace + 1, idx);
      }
    }
  }
  throw new Error(`Unbalanced braces for: ${signature}`);
}

function parseAuthctxPermissions(strippedSource: string): Map<string, string> {
  const perms = new Map<string, string>();
  for (const match of strippedSource.matchAll(/^\s*([A-Z][A-Za-z0-9]*)\s+Permission\s*=\s*"([^"]+)"/gm)) {
    const ident = match[1];
    const value = match[2];
    if (ident && value) {
      perms.set(ident, value);
    }
  }
  return perms;
}

function parseDomainPermissions(
  strippedSource: string,
  authctxPerms: ReadonlyMap<string, string>,
): Map<string, string> {
  const perms = new Map<string, string>();
  for (const match of strippedSource.matchAll(
    /^\s*(Perm[A-Z][A-Za-z0-9]*)\s+authctx\.Permission\s*=\s*(?:"([^"]+)"|authctx\.([A-Z][A-Za-z0-9]*))/gm,
  )) {
    const ident = match[1];
    const literalValue = match[2];
    const authctxIdent = match[3];
    if (!ident) {
      continue;
    }
    if (literalValue) {
      perms.set(ident, literalValue);
      continue;
    }
    if (authctxIdent) {
      const resolved = authctxPerms.get(authctxIdent);
      if (!resolved) {
        throw new Error(`Unresolved authctx.${authctxIdent} reference for ${ident}`);
      }
      perms.set(ident, resolved);
    }
  }
  return perms;
}

describe('OSS credential scope vocabulary and Go-TS parity', () => {
  afterEach(() => {
    setActiveLocale('en-US');
  });

  it('matches every customer-grantable OSS permission and excludes daemon-only access', () => {
    const ossServerRoot = resolve(import.meta.dirname, '../../../../../server');
    const authctxSource = stripGoComments(readFileSync(join(ossServerRoot, 'kernel/authctx/authctx.go'), 'utf8'));
    const authctxPerms = parseAuthctxPermissions(authctxSource);
    const selfRead = authctxPerms.get('SelfRead');
    expect(selfRead).toBe('iam:self:read');

    const domainsRoot = join(ossServerRoot, 'domains');
    const domainDirs = readdirSync(domainsRoot, { withFileTypes: true })
      .filter((entry) => entry.isDirectory() && !entry.name.startsWith('_'))
      .map((entry) => entry.name)
      .toSorted();

    const declaredPermByDomain = new Map<string, Map<string, string>>();
    const allDeclaredScopes = new Set<string>();
    for (const domainName of domainDirs) {
      const permPath = join(domainsRoot, domainName, 'public/permissions.go');
      if (!existsSync(permPath)) {
        continue;
      }
      const stripped = stripGoComments(readFileSync(permPath, 'utf8'));
      const domainPerms = parseDomainPermissions(stripped, authctxPerms);
      if (domainPerms.size > 0) {
        declaredPermByDomain.set(domainName, domainPerms);
        for (const value of domainPerms.values()) {
          allDeclaredScopes.add(value);
        }
      }
    }

    expect([...declaredPermByDomain.keys()].toSorted()).toEqual(['agentsession', 'iam', 'notifications', 'workspace']);

    const grantableScopes = new Set<string>();
    function collectRolePermissions(domain: string, signature: string) {
      const source = stripGoComments(readFileSync(join(domainsRoot, domain, 'public/permissions.go'), 'utf8'));
      const body = extractBracedBody(source, signature);
      for (const [ident] of body.matchAll(/\bPerm[A-Z][A-Za-z0-9]*\b/g)) {
        const value = declaredPermByDomain.get(domain)?.get(ident);
        expect(value, `Missing ${domain} permission constant for ${ident}`).toBeTruthy();
        if (value) grantableScopes.add(value);
      }
    }
    collectRolePermissions('iam', 'func PermissionsForRole(role Role)');

    // Workspace contributes tenant role grants. Only a daemon credential can connect.
    const workspaceModule = stripGoComments(readFileSync(join(domainsRoot, 'workspace/module.go'), 'utf8'));
    const workspaceRoles = extractBracedBody(workspaceModule, 'func (m *Module) RolePermissions()');
    const roles = [...workspaceRoles.matchAll(/"(\w+)"\s*:\s*public\.DefaultOwnerPermissions\(\)/g)];
    expect(roles.map((match) => match[1]).toSorted()).toEqual(['ADMIN', 'OWNER']);
    expect(workspaceRoles).not.toMatch(/PermConnect|workspace:connect/);
    collectRolePermissions('workspace', 'func DefaultOwnerPermissions()');
    expect(declaredPermByDomain.get('workspace')?.get('PermConnect')).toBe('workspace:connect');
    expect(grantableScopes.has('workspace:connect')).toBe(false);

    // Policy.NewPolicy seeds AccountPermissions with authctx.SelfRead.
    const iamPolicySource = stripGoComments(
      readFileSync(join(domainsRoot, 'iam/internal/service/shared/policy.go'), 'utf8'),
    );
    expect(iamPolicySource).toContain('authctx.SelfRead');
    if (selfRead) {
      grantableScopes.add(selfRead);
    }

    for (const [domain, permissions] of declaredPermByDomain) {
      if (domain === 'iam' || domain === 'workspace') continue;
      const source = stripGoComments(readFileSync(join(domainsRoot, domain, 'module.go'), 'utf8'));
      const body = extractBracedBody(source, 'func (*Module) RolePermissions()');
      const set = extractBracedBody(body, 'return app.RolePermissionSet');
      for (const [field] of set.matchAll(/\b(?:AccountPerms|TenantRoles):[^,{}]*\{/g)) {
        const grants = extractBracedBody(set, field);
        for (const [, ident] of grants.matchAll(/\bpublic\.(Perm[A-Z][A-Za-z0-9]*)\b/g)) {
          const scope = permissions.get(ident);
          if (!scope) throw new Error(`Missing ${domain} permission constant for ${ident}`);
          grantableScopes.add(scope);
        }
      }
    }

    const sortedGrantableFromGo = [...grantableScopes].toSorted();
    const sortedDeclaredFromGo = [...allDeclaredScopes].toSorted();
    const sortedTsScopes = [...OSS_GRANTABLE_SCOPES].toSorted();

    // 0 missing scopes and 0 stale/ghost scopes.
    expect([...sortedTsScopes, 'workspace:connect'].toSorted()).toEqual(sortedDeclaredFromGo);
    expect(sortedTsScopes).toEqual(sortedGrantableFromGo);

    // 0 missing domains and 0 stale/ghost domains.
    const expectedDomains = [...new Set(sortedGrantableFromGo.map((scope) => extractScopeDomain(scope)))].toSorted();
    expect([...OSS_SCOPE_DOMAINS].toSorted()).toEqual(expectedDomains);
  });

  it('translates all built-in OSS domains and scopes across en-US, zh-CN, and ja-JP without raw leaks', () => {
    for (const domain of OSS_SCOPE_DOMAINS) {
      const en = formatScopeDomainLabel(domain, { locale: 'en-US' });
      const zh = formatScopeDomainLabel(domain, { locale: 'zh-CN' });
      const ja = formatScopeDomainLabel(domain, { locale: 'ja-JP' });

      expect(en.trim().length, `en-US domain ${domain}`).toBeGreaterThan(0);
      expect(zh.trim().length, `zh-CN domain ${domain}`).toBeGreaterThan(0);
      expect(ja.trim().length, `ja-JP domain ${domain}`).toBeGreaterThan(0);

      expect(en, `en-US domain should not equal raw ${domain}`).not.toBe(domain);
      expect(zh, `zh-CN domain should contain Chinese script for ${domain}`).toMatch(HAN_RE);
      expect(zh, `zh-CN domain should differ from en-US for ${domain}`).not.toBe(en);
      expect(ja, `ja-JP domain should contain Japanese script for ${domain}`).toMatch(JAPANESE_SCRIPT_RE);
      expect(ja, `ja-JP domain should differ from en-US for ${domain}`).not.toBe(en);
    }

    for (const scope of OSS_GRANTABLE_SCOPES) {
      const en = lookupScopeLabel(scope, { locale: 'en-US' });
      const zh = lookupScopeLabel(scope, { locale: 'zh-CN' });
      const ja = lookupScopeLabel(scope, { locale: 'ja-JP' });

      expect(en, `en-US scope ${scope}`).toBeTruthy();
      expect(zh, `zh-CN scope ${scope}`).toBeTruthy();
      expect(ja, `ja-JP scope ${scope}`).toBeTruthy();

      expect(en, `en-US scope should not equal raw ${scope}`).not.toBe(scope);
      expect(zh, `zh-CN scope should contain Chinese script for ${scope}`).toMatch(HAN_RE);
      expect(zh, `zh-CN scope should differ from en-US for ${scope}`).not.toBe(en);
      expect(ja, `ja-JP scope should contain Japanese script for ${scope}`).toMatch(JAPANESE_SCRIPT_RE);
      expect(ja, `ja-JP scope should differ from en-US for ${scope}`).not.toBe(en);
    }

    expect(formatScopeDomainLabel('iam', { locale: 'en-US' })).toBe(getMessages('en-US').credential_scopeGroup_iam());
    expect(formatScopeLabel('iam:tenant:read', { locale: 'zh-CN' })).toBe(
      getMessages('zh-CN').credential_scope_iam_tenant_read(),
    );
    expect(formatScopeLabel('notifications:inbox:write', { locale: 'ja-JP' })).toBe(
      getMessages('ja-JP').credential_scope_notifications_inbox_write(),
    );
  });

  it('stays prototype-safe for constructor, __proto__, toString, valueOf, and hasOwnProperty', () => {
    for (const key of PROTOTYPE_KEYS) {
      expect(lookupScopeDomainLabel(key)).toBeUndefined();
      expect(typeof formatScopeDomainLabel(key)).toBe('string');
      expect(formatScopeDomainLabel(key).length).toBeGreaterThan(0);

      expect(lookupScopeLabel(key)).toBeUndefined();
      expect(formatScopeLabel(key)).toBe(key);
    }

    expect(lookupScopeDomainLabel('')).toBeUndefined();
    expect(formatScopeDomainLabel('')).toBe('');
    expect(lookupScopeLabel('   ')).toBeUndefined();
    expect(formatScopeLabel('   ')).toBe('');
  });

  it('supports composable 1-arg and 2-arg resolvers ahead of built-in OSS Maps and falls through on blank results', () => {
    const oneArgDomainResolver = vi.fn<(domain: string) => string | undefined>((domain) => {
      if (domain === 'acme') return 'Acme Widgets';
      if (domain === 'iam') return '   ';
      return undefined;
    });
    const twoArgScopeResolver = vi.fn<(scope: string, locale: Locale) => string | undefined>((scope, locale) => {
      if (scope === 'acme:widgets:read') return `Read widgets (${locale})`;
      if (scope === 'iam:tenant:read') return 'Custom tenant read';
      if (scope === 'iam:self:read') return '';
      return undefined;
    });

    expect(formatScopeDomainLabel(' ACME ', { locale: 'en-US', resolveScopeDomain: oneArgDomainResolver })).toBe(
      'Acme Widgets',
    );
    expect(oneArgDomainResolver).toHaveBeenCalledWith('acme', 'en-US');

    // Blank resolver output falls through cleanly to built-in OSS Map.
    expect(formatScopeDomainLabel('iam', { locale: 'en-US', resolveScopeDomain: oneArgDomainResolver })).toBe(
      getMessages('en-US').credential_scopeGroup_iam(),
    );

    // Unrecognized domain falls back to readable fallback title.
    expect(formatScopeDomainLabel('custom_ops', { locale: 'en-US', resolveScopeDomain: oneArgDomainResolver })).toBe(
      'Custom Ops',
    );

    expect(formatScopeLabel(' acme:widgets:read ', { locale: 'ja-JP', resolveScopeLabel: twoArgScopeResolver })).toBe(
      'Read widgets (ja-JP)',
    );
    expect(twoArgScopeResolver).toHaveBeenCalledWith('acme:widgets:read', 'ja-JP');

    // Host resolver can override a built-in OSS scope.
    expect(formatScopeLabel('iam:tenant:read', { locale: 'en-US', resolveScopeLabel: twoArgScopeResolver })).toBe(
      'Custom tenant read',
    );
    // Blank resolver output falls through cleanly to built-in OSS Map.
    expect(formatScopeLabel('iam:self:read', { locale: 'en-US', resolveScopeLabel: twoArgScopeResolver })).toBe(
      getMessages('en-US').credential_scope_iam_self_read(),
    );
    // Unrecognized scope falls back to trimmed raw scope identifier.
    expect(formatScopeLabel(' unknown:ops:run ', { locale: 'en-US', resolveScopeLabel: twoArgScopeResolver })).toBe(
      'unknown:ops:run',
    );

    // Active locale reactivity when locale option is omitted.
    setActiveLocale('zh-CN');
    expect(formatScopeDomainLabel('notifications')).toBe(getMessages('zh-CN').credential_scopeGroup_notifications());
    expect(formatScopeLabel('notifications:inbox:read')).toBe(
      getMessages('zh-CN').credential_scope_notifications_inbox_read(),
    );
  });

  it('keeps declarative OSS scope constraints aligned with OSS_GRANTABLE_SCOPES and validates across all locales', () => {
    const grantableSet = new Set<string>(OSS_GRANTABLE_SCOPES);
    const domainSet = new Set<string>(OSS_SCOPE_DOMAINS);

    for (const constraint of OSS_SCOPE_CONSTRAINTS) {
      expect(domainSet.has(constraint.domain)).toBe(true);
      expect(constraint.requiredScopes.length).toBeGreaterThan(0);
      expect(constraint.actionScopes.length).toBeGreaterThan(0);

      const requiredSet = new Set<string>(constraint.requiredScopes);
      for (const scope of [...constraint.requiredScopes, ...constraint.actionScopes]) {
        expect(grantableSet.has(scope)).toBe(true);
        expect(extractScopeDomain(scope)).toBe(constraint.domain);
      }
      for (const scope of constraint.actionScopes) {
        expect(requiredSet.has(scope)).toBe(false);
      }
    }

    const workspaceConstraint = OSS_SCOPE_CONSTRAINTS.find((c) => c.domain === 'workspace');
    expect(workspaceConstraint).toBeDefined();
    const allWorkspaceGrantable = OSS_GRANTABLE_SCOPES.filter((s) => extractScopeDomain(s) === 'workspace').toSorted();
    expect(
      [...(workspaceConstraint?.requiredScopes ?? []), ...(workspaceConstraint?.actionScopes ?? [])].toSorted(),
    ).toEqual(allWorkspaceGrantable);

    // Unrelated, empty, or properly paired workspace scopes pass validation.
    expect(validateCredentialScopes([])).toBeUndefined();
    expect(validateCredentialScopes(['iam:self:read', 'iam:tenant:read'])).toBeUndefined();
    for (const action of workspaceConstraint?.actionScopes ?? []) {
      expect(validateCredentialScopes(['workspace:team', action])).toBeUndefined();
    }

    // Incomplete pairing returns localized messages across en-US, zh-CN, and ja-JP.
    for (const incomplete of [
      ['workspace:team'],
      ['workspace:read'],
      ['workspace:write'],
      ['workspace:execute'],
      ['workspace:manage'],
    ]) {
      const enMsg = validateCredentialScopes(incomplete, { locale: 'en-US' });
      const zhMsg = validateCredentialScopes(incomplete, { locale: 'zh-CN' });
      const jaMsg = validateCredentialScopes(incomplete, { locale: 'ja-JP' });

      expect(enMsg).toBe(getMessages('en-US').credential_workspaceScopesIncomplete());
      expect(zhMsg).toBe(getMessages('zh-CN').credential_workspaceScopesIncomplete());
      expect(zhMsg).toMatch(HAN_RE);
      expect(zhMsg).not.toBe(enMsg);
      expect(jaMsg).toBe(getMessages('ja-JP').credential_workspaceScopesIncomplete());
      expect(jaMsg).toMatch(JAPANESE_SCRIPT_RE);
      expect(jaMsg).not.toBe(enMsg);
    }

    setActiveLocale('ja-JP');
    expect(validateCredentialScopes(['workspace:team'])).toBe(
      getMessages('ja-JP').credential_workspaceScopesIncomplete(),
    );
  });
});
