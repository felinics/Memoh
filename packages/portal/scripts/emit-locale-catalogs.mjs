#!/usr/bin/env node
/**
 * Emits per-locale ES module facades under src/paraglide/catalogs/{locale}.js that re-export
 * compiled Paraglide locale-module functions under their original camelCase/snake_case keys
 * without importing messages/_index.js or sibling locale bundles.
 */
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

const pkgRoot = resolve(import.meta.dirname, '..');
const settingsPath = join(pkgRoot, 'project.inlang', 'settings.json');
const paraglideDir = join(pkgRoot, 'src', 'paraglide');
const indexPath = join(paraglideDir, 'messages', '_index.js');
const catalogsDir = join(paraglideDir, 'catalogs');

const settings = JSON.parse(readFileSync(settingsPath, 'utf8'));
const locales = Array.isArray(settings.locales) ? settings.locales : [];
const baseLocale = typeof settings.baseLocale === 'string' ? settings.baseLocale : 'en-US';

if (locales.length === 0) {
  throw new Error('project.inlang/settings.json declares no locales');
}
if (!existsSync(indexPath)) {
  throw new Error(`Missing compiled Paraglide index at ${indexPath}; run paraglide-js compile first`);
}

const indexSource = readFileSync(indexPath, 'utf8');
const exportPairs = [];

for (const line of indexSource.split('\n')) {
  const aliasMatch = line.match(/^export \{ ([A-Za-z0-9_$]+) as "([^"]+)" \};?$/);
  if (aliasMatch) {
    exportPairs.push({ localId: aliasMatch[1], exportName: aliasMatch[2] });
    continue;
  }
  const directMatch = line.match(/^export const ([A-Za-z0-9_$]+) =/);
  if (directMatch) {
    exportPairs.push({ localId: directMatch[1], exportName: directMatch[1] });
  }
}

const baseMessagesPath = join(pkgRoot, 'messages', `${baseLocale}.json`);
const baseCatalog = JSON.parse(readFileSync(baseMessagesPath, 'utf8'));
const expectedKeys = Object.keys(baseCatalog)
  .filter((key) => key !== '$schema')
  .toSorted();
const actualKeys = exportPairs.map((pair) => pair.exportName).toSorted();

if (
  expectedKeys.length === 0 ||
  expectedKeys.length !== actualKeys.length ||
  expectedKeys.some((key, idx) => key !== actualKeys[idx])
) {
  throw new Error(
    `Compiled Paraglide exports (${actualKeys.length}) do not match ${baseLocale}.json keys (${expectedKeys.length})`,
  );
}

exportPairs.sort((a, b) => (a.exportName < b.exportName ? -1 : a.exportName > b.exportName ? 1 : 0));

const exportLines = exportPairs.map(({ localId, exportName }) =>
  localId === exportName ? `  ${localId},` : `  ${localId} as ${exportName},`,
);

mkdirSync(catalogsDir, { recursive: true });

for (const locale of locales) {
  const localeModulePath = join(paraglideDir, 'messages', `${locale}.js`);
  if (!existsSync(localeModulePath)) {
    throw new Error(`Missing compiled locale module ${localeModulePath}`);
  }

  const jsContent = `/* eslint-disable */\nexport {\n${exportLines.join('\n')}\n} from '../messages/${locale}.js';\n`;
  const dtsContent = `export * from '../messages/_index.js';\n`;

  writeFileSync(join(catalogsDir, `${locale}.js`), jsContent, 'utf8');
  writeFileSync(join(catalogsDir, `${locale}.d.ts`), dtsContent, 'utf8');
}
