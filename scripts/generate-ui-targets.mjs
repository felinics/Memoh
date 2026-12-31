#!/usr/bin/env node
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'
import { buildTargetHref } from '../packages/core/src/targets/href.ts'
import { findDomainEntryForTarget, isValidTargetKey, resolveTargetKey } from '../packages/core/src/targets/key.ts'
import { shortcutTarget } from '../apps/web/src/pages/settings/appearance/shortcut-labels.ts'

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..')
const SRC_DIR = path.join(REPO_ROOT, 'apps/web/src')
const ROUTER_PATH = path.join(SRC_DIR, 'application/router.tsx')
const DEFAULT_OUT_PATH = path.join(REPO_ROOT, 'apps/web/dist/ui-targets.json')

const EDITION_FILES = {
  cloud: {
    manifest: path.join(SRC_DIR, 'editions/cloud/targets.manifest.ts'),
    edition: path.join(SRC_DIR, 'editions/cloud/index.ts'),
  },
  oss: {
    manifest: path.join(SRC_DIR, 'editions/oss/index.ts'),
    edition: path.join(SRC_DIR, 'editions/oss/index.ts'),
  },
}

const HASH_PATTERN = /^#settings(?:\/[a-z0-9-]+)*$/
const IGNORED_TAGS = new Set(['a', 'area', 'form', 'base'])
const IGNORED_ATTRS = new Set(['_blank', '_self', '_parent', '_top'])
const SKIP_DIRS = new Set(['node_modules', 'dist', 'paraglide', 'generated'])
const DYNAMIC_SCOPE = Symbol('DYNAMIC_SCOPE')

const resolveEdition = (raw) => (typeof raw === 'string' && raw.trim().toLowerCase() === 'cloud' ? 'cloud' : 'oss')
const parseFile = (file) =>
  ts.createSourceFile(file, fs.readFileSync(file, 'utf8'), ts.ScriptTarget.Latest, true, file.endsWith('.tsx') ? ts.ScriptKind.TSX : ts.ScriptKind.TS)

function propName(node) {
  return ts.isIdentifier(node) || ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node) ? node.text : null
}

function resolveLocalModule(fromFile, specifier) {
  if (!specifier.startsWith('.')) return null
  const base = path.resolve(path.dirname(fromFile), specifier)
  for (const ext of ['', '.ts', '.tsx', '.js', '.mjs', '/index.ts', '/index.tsx', '/index.js', '/index.mjs']) {
    const candidate = base + ext
    if (fs.existsSync(candidate) && fs.statSync(candidate).isFile()) return candidate
  }
  return null
}

function evalStatic(node, env = new Map()) {
  if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) return node.text
  if (node.kind === ts.SyntaxKind.TrueKeyword) return true
  if (node.kind === ts.SyntaxKind.FalseKeyword) return false
  if (ts.isNumericLiteral(node)) return Number(node.text)
  if (ts.isIdentifier(node)) return env.get(node.text)
  if (ts.isAsExpression(node) || ts.isSatisfiesExpression(node) || ts.isParenthesizedExpression(node)) {
    return evalStatic(node.expression, env)
  }
  if (ts.isArrayLiteralExpression(node)) {
    return node.elements.flatMap((el) => {
      if (!ts.isSpreadElement(el)) return [evalStatic(el, env)]
      const spread = evalStatic(el.expression, env)
      return Array.isArray(spread) ? spread : [undefined]
    })
  }
  if (ts.isObjectLiteralExpression(node)) {
    const obj = {}
    for (const prop of node.properties) {
      if (ts.isPropertyAssignment(prop)) {
        const key = propName(prop.name)
        if (key !== null) obj[key] = evalStatic(prop.initializer, env)
      } else if (ts.isSpreadAssignment(prop)) {
        const spread = evalStatic(prop.expression, env)
        if (spread && typeof spread === 'object' && !Array.isArray(spread)) Object.assign(obj, spread)
      }
    }
    return obj
  }
  return undefined
}

function loadBindings(filePath, cache = new Map(), visiting = new Set()) {
  const file = path.resolve(filePath)
  if (cache.has(file)) return cache.get(file)
  const env = new Map()
  if (visiting.has(file) || !fs.existsSync(file)) return env
  visiting.add(file)

  for (const stmt of parseFile(file).statements) {
    if (ts.isImportDeclaration(stmt) && !stmt.importClause?.isTypeOnly && ts.isStringLiteral(stmt.moduleSpecifier)) {
      const target = resolveLocalModule(file, stmt.moduleSpecifier.text)
      const named = stmt.importClause?.namedBindings
      if (!target || !named || !ts.isNamedImports(named)) continue
      const imported = loadBindings(target, cache, visiting)
      for (const el of named.elements) {
        if (el.isTypeOnly) continue
        const from = el.propertyName ? el.propertyName.text : el.name.text
        if (imported.has(from)) env.set(el.name.text, imported.get(from))
      }
    } else if (ts.isVariableStatement(stmt)) {
      for (const decl of stmt.declarationList.declarations) {
        if (!ts.isIdentifier(decl.name) || !decl.initializer) continue
        const val = evalStatic(decl.initializer, env)
        if (val !== undefined) env.set(decl.name.text, val)
      }
    }
  }

  visiting.delete(file)
  cache.set(file, env)
  return env
}

function readManifest(manifestPath) {
  const bindings = loadBindings(manifestPath)
  for (const [name, value] of bindings) {
    if (name.endsWith('TargetManifest') && value && typeof value === 'object') {
      return {
        domains: Array.isArray(value.domains) ? value.domains : [],
        moved: value.moved && typeof value.moved === 'object' ? value.moved : {},
      }
    }
  }
  throw new Error(`Could not parse static TargetManifest from ${manifestPath}`)
}

function readRegisteredRoutes(routerPath, editionPath) {
  const routes = new Set()
  if (fs.existsSync(routerPath)) {
    const registry = loadBindings(routerPath).get('ROUTE_ACCESS_REGISTRY')
    if (registry && typeof registry === 'object') {
      for (const route of Object.keys(registry)) routes.add(route)
    }
  }
  if (fs.existsSync(editionPath)) {
    const visit = (node) => {
      if (ts.isPropertyAssignment(node) && propName(node.name) === 'routes' && ts.isArrayLiteralExpression(node.initializer)) {
        for (const el of node.initializer.elements) {
          if (!ts.isObjectLiteralExpression(el)) continue
          for (const prop of el.properties) {
            if (ts.isPropertyAssignment(prop) && propName(prop.name) === 'path') {
              const route = evalStatic(prop.initializer)
              if (typeof route === 'string') routes.add(route)
            }
          }
        }
      }
      ts.forEachChild(node, visit)
    }
    visit(parseFile(editionPath))
  }
  return routes
}

function collectSourceFiles(dir, edition, out = []) {
  const excluded = path.join('editions', edition === 'oss' ? 'cloud' : 'oss')
  for (const entry of fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) {
      if (!SKIP_DIRS.has(entry.name) && !full.endsWith(excluded)) collectSourceFiles(full, edition, out)
    } else if ((entry.name.endsWith('.ts') || entry.name.endsWith('.tsx')) && !entry.name.endsWith('.d.ts')) {
      out.push(full)
    }
  }
  return out
}

function readJsxAttr(attrs, name) {
  for (const prop of attrs.properties) {
    if (!ts.isJsxAttribute(prop) || prop.name.getText() !== name) continue
    if (!prop.initializer) return { found: true, value: null }
    if (ts.isStringLiteral(prop.initializer)) return { found: true, value: prop.initializer.text }
    if (ts.isJsxExpression(prop.initializer) && prop.initializer.expression) {
      const expr = prop.initializer.expression
      if (ts.isStringLiteral(expr) || ts.isNoSubstitutionTemplateLiteral(expr)) return { found: true, value: expr.text }
      return { found: true, value: null, expr }
    }
    return { found: true, value: null }
  }
  return { found: false, value: null }
}

function scanShortcutTargets() {
  const file = 'packages/core/src/commands/keyboard-bindings.ts'
  const bindings = loadBindings(path.join(REPO_ROOT, file)).get('keyboardBindings')
  if (!Array.isArray(bindings) || bindings.some((b) => !b?.i18nKey)) {
    throw new Error(`Could not read static keyboard bindings in ${file}`)
  }
  return bindings.filter((b) => !b.hiddenInSettings).map((b) => ({ key: shortcutTarget(b.i18nKey), file }))
}

function scanStaticTargets(srcDir, edition) {
  const discovered = []
  const errors = []

  for (const filePath of collectSourceFiles(srcDir, edition)) {
    const text = fs.readFileSync(filePath, 'utf8')
    if (!text.includes('TargetScope') && !text.includes('useUiTarget') && !/\btarget\s*=/.test(text)) continue
    const sf = parseFile(filePath)
    const rel = path.relative(REPO_ROOT, filePath).replace(/\\/g, '/')

    const visit = (node, scopes) => {
      if (ts.isJsxElement(node) || ts.isJsxSelfClosingElement(node)) {
        const open = ts.isJsxElement(node) ? node.openingElement : node
        const tag = open.tagName.getText(sf)
        let nextScopes = scopes

        if (tag === 'TargetScope') {
          const prefix = readJsxAttr(open.attributes, 'prefix')
          if (prefix.found) {
            if (prefix.value === null) nextScopes = [...scopes, DYNAMIC_SCOPE]
            else if (!isValidTargetKey(prefix.value)) errors.push(`Invalid <TargetScope prefix="${prefix.value}"> in ${rel}`)
            else nextScopes = [...scopes, prefix.value]
          }
        } else {
          const attr = readJsxAttr(open.attributes, 'target')
          if (attr.expr && ts.isCallExpression(attr.expr) && attr.expr.expression.getText(sf) === 'shortcutTarget') {
            discovered.push(...scanShortcutTargets())
          } else if (attr.value !== null && !IGNORED_TAGS.has(tag) && !IGNORED_ATTRS.has(attr.value)) {
            if (!isValidTargetKey(attr.value)) errors.push(`Invalid target="${attr.value}" on <${tag}> in ${rel}`)
            else if (!scopes.includes(DYNAMIC_SCOPE)) {
              discovered.push({ key: scopes.length ? `${scopes.join('.')}.${attr.value}` : attr.value, file: rel })
            }
          }
        }
        if (ts.isJsxElement(node)) for (const child of node.children) visit(child, nextScopes)
        return
      }

      if (ts.isCallExpression(node) && ts.isIdentifier(node.expression) && node.expression.text === 'useUiTarget' && node.arguments.length >= 1) {
        const arg0 = node.arguments[0]
        if (ts.isStringLiteral(arg0) || ts.isNoSubstitutionTemplateLiteral(arg0)) {
          if (!isValidTargetKey(arg0.text)) {
            errors.push(`Invalid useUiTarget("${arg0.text}") in ${rel}`)
          } else {
            const arg1 = node.arguments[1]
            const isAbsolute = Boolean(arg1 && ts.isObjectLiteralExpression(arg1) && evalStatic(arg1)?.absolute === true)
            if (isAbsolute || !scopes.includes(DYNAMIC_SCOPE)) {
              discovered.push({ key: !isAbsolute && scopes.length ? `${scopes.join('.')}.${arg0.text}` : arg0.text, file: rel })
            }
          }
        }
      }
      ts.forEachChild(node, (child) => visit(child, scopes))
    }

    visit(sf, [])
  }

  return { discovered, errors }
}

export function normalizeCatalogOrigin(value) {
  const origin = value?.trim().replace(/\/+$/, '')
  if (!origin) return ''
  const url = new URL(origin)
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password || url.pathname !== '/' || url.search || url.hash) {
    throw new Error('VITE_PUBLIC_ORIGIN must be an HTTP(S) origin')
  }
  return url.origin
}

function renderMarkdown({ edition, targets, domains, moved }) {
  const lines = [
    `# Memoh UI targets (${edition})`,
    '',
    'See ui-targets.json for routes, parameters and access requirements.',
    '',
    ...domains.map((d) => `- ${d.description ?? d.prefix} — ${targets.filter((t) => t.domain === d.prefix).map((t) => `\`${t.href}\``).join(', ')}`),
  ]
  const movedEntries = Object.entries(moved)
  if (movedEntries.length) {
    lines.push('', '## Renamed prefixes', '', ...movedEntries.map(([from, to]) => `- \`${from}\` → \`${to}\``))
  }
  return `${lines.join('\n')}\n`
}

export function generateUiTargets(options = {}) {
  const edition = resolveEdition(options.edition ?? process.env.VITE_EDITION)
  const origin = normalizeCatalogOrigin(options.publicOrigin ?? process.env.VITE_PUBLIC_ORIGIN)
  const manifest = readManifest(options.manifestPath ?? EDITION_FILES[edition].manifest)
  const registeredRoutes = readRegisteredRoutes(options.routerPath ?? ROUTER_PATH, options.editionPath ?? EDITION_FILES[edition].edition)
  const errors = []

  const seenPrefixes = new Set()
  const validDomains = []
  for (const d of manifest.domains) {
    if (!d || typeof d !== 'object') { errors.push('Invalid domain entry in manifest'); continue }
    if (!isValidTargetKey(d.prefix)) { errors.push(`Invalid domain prefix: "${d.prefix}"`); continue }
    if (seenPrefixes.has(d.prefix)) { errors.push(`Duplicate domain prefix: "${d.prefix}"`); continue }
    seenPrefixes.add(d.prefix)
    if (d.hostRoute && registeredRoutes.size > 0 && !registeredRoutes.has(d.hostRoute)) {
      errors.push(`Unknown hostRoute "${d.hostRoute}" for domain "${d.prefix}"`)
    }
    if (d.hostHash && !HASH_PATTERN.test(d.hostHash)) {
      errors.push(`Invalid hostHash "${d.hostHash}" for domain "${d.prefix}" (must start with #settings)`)
    }
    validDomains.push({
      prefix: d.prefix,
      ...(d.hostRoute ? { hostRoute: d.hostRoute } : {}),
      ...(d.missingParamTarget ? { missingParamTarget: d.missingParamTarget } : {}),
      ...(d.hostHash ? { hostHash: d.hostHash } : {}),
      ...(Array.isArray(d.params) && d.params.length ? { params: [...d.params] } : {}),
      ...(d.gate ? { gate: d.gate } : {}),
      kind: d.kind ?? 'navigate',
      safety: d.safety ?? 'readonly',
      ...(d.description ? { description: d.description } : {}),
    })
  }

  for (const [from, to] of Object.entries(manifest.moved)) {
    const resolved = resolveTargetKey(from, manifest.moved)
    if (!isValidTargetKey(to) || !resolved) errors.push(`Invalid or cyclic moved rule: "${from}" -> "${to}"`)
    else if (!findDomainEntryForTarget(resolved, validDomains)) {
      errors.push(`Dead link in moved rule: "${from}" resolves to "${resolved}" which matches no declared domain`)
    }
  }

  const scan = scanStaticTargets(options.srcDir ?? SRC_DIR, edition)
  errors.push(...scan.errors)

  const seenKeys = new Map()
  const staticTargets = []
  for (const { key, file } of scan.discovered) {
    if (!isValidTargetKey(key)) { errors.push(`Invalid target "${key}" in ${file}`); continue }
    if (seenKeys.has(key)) { errors.push(`Duplicate static target key "${key}" in ${file} (already declared in ${seenKeys.get(key)})`); continue }
    seenKeys.set(key, file)
    const domain = findDomainEntryForTarget(key, validDomains)
    if (!domain) { errors.push(`Orphan static target key "${key}" in ${file} does not belong to any declared domain`); continue }
    const routing = { ...domain }
    delete routing.prefix
    delete routing.description
    staticTargets.push({ key, domain: domain.prefix, ...routing })
  }

  if (errors.length) return { ok: false, errors, json: null, payload: null }

  const domains = [...validDomains].sort((a, b) => a.prefix.localeCompare(b.prefix))
  const moved = Object.fromEntries(Object.entries(manifest.moved).sort(([a], [b]) => a.localeCompare(b)))
  const targetMap = new Map(domains.map(({ prefix, ...rest }) => [prefix, { key: prefix, domain: prefix, ...rest }]))
  for (const entry of staticTargets) if (!targetMap.has(entry.key)) targetMap.set(entry.key, entry)

  for (const { prefix, missingParamTarget } of domains) {
    if (!missingParamTarget) continue
    const dest = targetMap.get(missingParamTarget)
    if (!dest || dest.missingParamTarget) errors.push(`Invalid missing parameter destination for "${prefix}": "${missingParamTarget}"`)
  }
  if (errors.length) return { ok: false, errors, json: null, payload: null }

  const targets = [...targetMap.values()]
    .sort((a, b) => a.key.localeCompare(b.key))
    .map((t) => ({ ...t, href: buildTargetHref(origin, t.key) }))

  const payload = { schemaVersion: 1, edition, domains, moved, targets }
  return { ok: true, errors: [], json: `${JSON.stringify(payload, null, 2)}\n`, markdown: renderMarkdown(payload), payload }
}

function runCli() {
  const argv = process.argv.slice(2)
  const check = argv.includes('--check')
  const flag = (name) => {
    const i = argv.indexOf(name)
    return i >= 0 ? argv[i + 1] : null
  }
  const edition = resolveEdition(flag('--edition') ?? process.env.VITE_EDITION)
  const outArg = flag('--out')
  const outPath = outArg ? path.resolve(outArg) : DEFAULT_OUT_PATH
  const result = generateUiTargets({ edition })

  if (!result.ok) {
    console.error('[ui-targets] Validation failed:\n' + result.errors.map((e) => `  - ${e}`).join('\n'))
    process.exit(1)
  }

  const files = [[outPath, result.json], [outPath.replace(/(\.json)?$/, '.md'), result.markdown]]
  if (check) {
    if (outArg) {
      for (const [file, expected] of files) {
        if (!fs.existsSync(file) || fs.readFileSync(file, 'utf8') !== expected) {
          console.error(`[ui-targets] Drift detected in ${file}. Re-run targets:generate.`)
          process.exit(1)
        }
      }
    }
    console.log(`[ui-targets] OK (${result.payload.domains.length} domains, ${Object.keys(result.payload.moved).length} moved rules, ${result.payload.targets.length} targets).`)
    return
  }

  fs.mkdirSync(path.dirname(outPath), { recursive: true })
  for (const [file, content] of files) fs.writeFileSync(file, content, 'utf8')
  console.log(`[ui-targets] Wrote ${outPath} and ${files[1][0]} (${result.payload.domains.length} domains, ${result.payload.targets.length} targets).`)
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  runCli()
}
