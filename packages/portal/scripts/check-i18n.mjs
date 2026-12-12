#!/usr/bin/env node
/**
 * Validates Paraglide v3 message catalogs for @memoh/portal:
 * - project.inlang/settings.json schema and locale declarations
 * - duplicate JSON key detection via raw scanner
 * - valid JSON object with Inlang message-format $schema
 * - valid JS identifier keys (excluding reserved words)
 * - non-empty string values across all locales
 * - identical key sets and identical {param} placeholder sets across en-US / zh-CN / ja-JP
 * - absence of legacy Vue i18n / double-mustache / printf / positional placeholder syntax
 */
import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

const pkgRoot = resolve(import.meta.dirname, '..');
const settingsPath = join(pkgRoot, 'project.inlang', 'settings.json');
const messagesDir = join(pkgRoot, 'messages');

const EXPECTED_SCHEMA = 'https://inlang.com/schema/inlang-message-format';
const EXPECTED_BASE_LOCALE = 'en-US';
const EXPECTED_LOCALES = ['en-US', 'zh-CN', 'ja-JP'];

const VALID_JS_IDENT_RE = /^[A-Za-z_$][A-Za-z0-9_$]*$/;
const RESERVED_JS_WORDS = new Set([
  'arguments',
  'await',
  'break',
  'case',
  'catch',
  'class',
  'const',
  'continue',
  'debugger',
  'default',
  'delete',
  'do',
  'else',
  'enum',
  'eval',
  'export',
  'extends',
  'false',
  'finally',
  'for',
  'function',
  'if',
  'implements',
  'import',
  'in',
  'instanceof',
  'interface',
  'let',
  'm',
  'new',
  'null',
  'package',
  'private',
  'protected',
  'public',
  'return',
  'static',
  'super',
  'switch',
  'this',
  'throw',
  'true',
  'try',
  'typeof',
  'var',
  'void',
  'while',
  'with',
  'yield',
]);

const LEGACY_I18N_PATTERNS = [
  { re: /\{\{|\}\}/, reason: 'legacy double-mustache syntax ({{...}})' },
  { re: /@(?:\.[a-z]+)?:/, reason: 'legacy Vue i18n linked message syntax (@:key)' },
  { re: /%\{[^}]+\}/, reason: 'legacy interpolated placeholder syntax (%{...})' },
  { re: /(?:^|[^%])%[sd]/, reason: 'legacy printf placeholder (%s / %d)' },
  { re: /\{\d+\}/, reason: 'legacy positional placeholder ({0}); use named {param}' },
  { re: /\s\|\s/, reason: 'legacy Vue i18n pipe pluralization syntax (a | b)' },
];

/**
 * Scans raw JSON text for duplicate object keys at the same nesting level
 * because JSON.parse silently overwrites duplicates.
 */
function findDuplicateJsonKeys(raw) {
  const duplicates = [];
  const len = raw.length;
  let i = 0;
  let line = 1;

  function skipWs() {
    while (i < len) {
      const ch = raw[i];
      if (ch === '\n') {
        line += 1;
        i += 1;
      } else if (ch === ' ' || ch === '\t' || ch === '\r') {
        i += 1;
      } else {
        break;
      }
    }
  }

  function readString() {
    const startLine = line;
    const start = i;
    i += 1;
    while (i < len) {
      const ch = raw[i];
      if (ch === '\\') {
        i += 2;
        continue;
      }
      if (ch === '\n') {
        line += 1;
      }
      if (ch === '"') {
        i += 1;
        return { value: JSON.parse(raw.slice(start, i)), line: startLine };
      }
      i += 1;
    }
    throw new SyntaxError(`Unterminated string literal starting at line ${startLine}`);
  }

  function skipValue() {
    skipWs();
    if (i >= len) return;
    const ch = raw[i];
    if (ch === '{') {
      parseObject();
    } else if (ch === '[') {
      parseArray();
    } else if (ch === '"') {
      readString();
    } else {
      while (i < len && !',}] \t\r\n'.includes(raw[i])) {
        i += 1;
      }
    }
  }

  function parseArray() {
    i += 1;
    skipWs();
    if (raw[i] === ']') {
      i += 1;
      return;
    }
    while (i < len) {
      skipValue();
      skipWs();
      if (raw[i] === ',') {
        i += 1;
      } else if (raw[i] === ']') {
        i += 1;
        return;
      } else {
        break;
      }
    }
  }

  function parseObject() {
    i += 1;
    const seen = new Map();
    skipWs();
    if (raw[i] === '}') {
      i += 1;
      return;
    }
    while (i < len) {
      skipWs();
      if (raw[i] !== '"') break;
      const key = readString();
      if (seen.has(key.value)) {
        duplicates.push({
          key: key.value,
          firstLine: seen.get(key.value),
          duplicateLine: key.line,
        });
      } else {
        seen.set(key.value, key.line);
      }
      skipWs();
      if (raw[i] === ':') {
        i += 1;
      }
      skipValue();
      skipWs();
      if (raw[i] === ',') {
        i += 1;
      } else if (raw[i] === '}') {
        i += 1;
        return;
      } else {
        break;
      }
    }
  }

  skipValue();
  return duplicates;
}

function extractPlaceholders(value) {
  const placeholders = new Set();
  const invalid = [];
  let depth = 0;
  let start = -1;

  for (let idx = 0; idx < value.length; idx += 1) {
    const ch = value[idx];
    if (ch === '\\' && idx + 1 < value.length) {
      idx += 1;
      continue;
    }
    if (ch === '{') {
      if (depth === 0) {
        start = idx;
      }
      depth += 1;
    } else if (ch === '}') {
      if (depth === 0) {
        invalid.push('unmatched closing brace "}"');
      } else {
        depth -= 1;
        if (depth === 0 && start >= 0) {
          const inner = value.slice(start + 1, idx);
          if (!VALID_JS_IDENT_RE.test(inner)) {
            invalid.push(`invalid placeholder "{${inner}}"`);
          } else {
            placeholders.add(inner);
          }
          start = -1;
        }
      }
    }
  }

  if (depth !== 0) {
    invalid.push('unclosed opening brace "{"');
  }

  return { placeholders: [...placeholders].toSorted((a, b) => (a < b ? -1 : a > b ? 1 : 0)), invalid };
}

const errors = [];

if (!existsSync(settingsPath)) {
  errors.push('project.inlang/settings.json is missing');
} else {
  try {
    const settings = JSON.parse(readFileSync(settingsPath, 'utf8'));
    if (settings.baseLocale !== EXPECTED_BASE_LOCALE) {
      errors.push(
        `project.inlang/settings.json: baseLocale must be "${EXPECTED_BASE_LOCALE}", got "${settings.baseLocale}"`,
      );
    }
    const configuredLocales = Array.isArray(settings.locales) ? settings.locales : [];
    for (const loc of EXPECTED_LOCALES) {
      if (!configuredLocales.includes(loc)) {
        errors.push(`project.inlang/settings.json: missing required locale "${loc}"`);
      }
    }
    const pathPattern = settings['plugin.inlang.messageFormat']?.pathPattern;
    if (pathPattern !== './messages/{locale}.json') {
      errors.push(
        `project.inlang/settings.json: plugin.inlang.messageFormat.pathPattern must be "./messages/{locale}.json", got "${pathPattern}"`,
      );
    }
  } catch (err) {
    errors.push(`project.inlang/settings.json: invalid JSON (${err.message})`);
  }
}

if (!existsSync(messagesDir)) {
  errors.push('messages/ directory is missing');
} else {
  const unexpectedFiles = readdirSync(messagesDir).filter(
    (file) => file.endsWith('.json') && !EXPECTED_LOCALES.includes(file.slice(0, -5)),
  );
  for (const file of unexpectedFiles) {
    errors.push(`messages/${file}: unexpected JSON file outside configured locales (${EXPECTED_LOCALES.join(', ')})`);
  }
}

const catalogs = new Map();
const placeholdersByLocale = new Map();

for (const locale of EXPECTED_LOCALES) {
  const filePath = join(messagesDir, `${locale}.json`);
  const relFile = `messages/${locale}.json`;
  if (!existsSync(filePath)) {
    errors.push(`${relFile}: missing locale catalog`);
    continue;
  }

  const raw = readFileSync(filePath, 'utf8');
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch (err) {
    errors.push(`${relFile}: invalid JSON (${err.message})`);
    continue;
  }

  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    errors.push(`${relFile}: root must be a plain JSON object`);
    continue;
  }

  try {
    for (const dup of findDuplicateJsonKeys(raw)) {
      errors.push(
        `${relFile}:${dup.duplicateLine}: duplicate JSON key "${dup.key}" (first defined at line ${dup.firstLine})`,
      );
    }
  } catch (err) {
    errors.push(`${relFile}: raw duplicate key scan failed (${err.message})`);
  }

  if (parsed.$schema !== EXPECTED_SCHEMA) {
    errors.push(`${relFile}: "$schema" must be "${EXPECTED_SCHEMA}"`);
  }

  const entries = new Map();
  const localePlaceholders = new Map();

  for (const [key, value] of Object.entries(parsed)) {
    if (key === '$schema') continue;

    if (!VALID_JS_IDENT_RE.test(key)) {
      errors.push(`${relFile}: key "${key}" is not a valid JavaScript identifier`);
    } else if (RESERVED_JS_WORDS.has(key)) {
      errors.push(`${relFile}: key "${key}" collides with a reserved JavaScript identifier`);
    }

    if (typeof value !== 'string') {
      errors.push(
        `${relFile}: key "${key}" must map to a flat string, got ${Array.isArray(value) ? 'array' : typeof value}`,
      );
      continue;
    }

    if (value.trim().length === 0) {
      errors.push(`${relFile}: key "${key}" must not be empty`);
      continue;
    }

    for (const pattern of LEGACY_I18N_PATTERNS) {
      if (pattern.re.test(value)) {
        errors.push(`${relFile}: key "${key}" contains ${pattern.reason}`);
      }
    }

    const { placeholders, invalid } = extractPlaceholders(value);
    for (const issue of invalid) {
      errors.push(`${relFile}: key "${key}" has ${issue}`);
    }

    entries.set(key, value);
    localePlaceholders.set(key, placeholders);
  }

  catalogs.set(locale, entries);
  placeholdersByLocale.set(locale, localePlaceholders);
}

const baseEntries = catalogs.get(EXPECTED_BASE_LOCALE);
const basePlaceholders = placeholdersByLocale.get(EXPECTED_BASE_LOCALE);

if (baseEntries && basePlaceholders) {
  const baseKeys = [...baseEntries.keys()].toSorted((a, b) => (a < b ? -1 : a > b ? 1 : 0));

  for (const locale of EXPECTED_LOCALES) {
    if (locale === EXPECTED_BASE_LOCALE) continue;
    const entries = catalogs.get(locale);
    const localePlaceholders = placeholdersByLocale.get(locale);
    if (!entries || !localePlaceholders) continue;

    for (const key of baseKeys) {
      if (!entries.has(key)) {
        errors.push(`messages/${locale}.json: missing key "${key}" (present in ${EXPECTED_BASE_LOCALE})`);
        continue;
      }
      const expectedParams = basePlaceholders.get(key) ?? [];
      const actualParams = localePlaceholders.get(key) ?? [];
      if (expectedParams.join(',') !== actualParams.join(',')) {
        errors.push(
          `messages/${locale}.json: key "${key}" placeholders [${actualParams.join(', ')}] do not match ${EXPECTED_BASE_LOCALE} [${expectedParams.join(', ')}]`,
        );
      }
    }

    for (const key of entries.keys()) {
      if (!baseEntries.has(key)) {
        errors.push(`messages/${locale}.json: unexpected extra key "${key}" (missing from ${EXPECTED_BASE_LOCALE})`);
      }
    }
  }
}

if (errors.length > 0) {
  console.error(`portal i18n check failed (${errors.length} violation(s)):\n`);
  for (const err of errors) console.error(`  x ${err}`);
  process.exit(1);
}

console.log(
  `ok  portal i18n catalog checks passed (${baseEntries?.size ?? 0} keys x ${EXPECTED_LOCALES.length} locales)`,
);
