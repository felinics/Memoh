import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

export const DEFAULT_LOCALES = ['en', 'zh', 'ja']

const JS_IDENTIFIER_RE = /^[A-Za-z_$][A-Za-z0-9_$]*$/
const PLACEHOLDER_RE = /\{([A-Za-z_][A-Za-z0-9_]*)\}/g
const INPUT_DECLARATION_RE = /^input\s+([A-Za-z_][A-Za-z0-9_]*)(?:\s|$)/
const VUE_I18N_PLURAL_PIPE_RE = /\s\|\s/
const VUE_I18N_LITERAL_ESCAPE_RE = /\{'[^']*'\}/
const VUE_I18N_LINKED_MSG_RE = /@:[A-Za-z0-9_.-]+/

/**
 * Scan raw JSON text for duplicate keys within the same JSON object.
 * Standard `JSON.parse` silently drops earlier duplicates, so this parser walks
 * tokens directly.
 */
export function findDuplicateJsonKeys(rawText) {
  const duplicates = []
  const stack = []
  let i = 0
  const len = rawText.length

  const skipWhitespace = () => {
    while (i < len && (rawText[i] === ' ' || rawText[i] === '\t' || rawText[i] === '\n' || rawText[i] === '\r')) {
      i += 1
    }
  }

  const readString = () => {
    // Assumes rawText[i] === '"'
    let out = ''
    i += 1
    while (i < len) {
      const ch = rawText[i]
      if (ch === '\\') {
        const next = rawText[i + 1]
        if (next === 'u') {
          const hex = rawText.slice(i + 2, i + 6)
          out += String.fromCharCode(parseInt(hex, 16))
          i += 6
        } else {
          const escapes = { '"': '"', '\\': '\\', '/': '/', b: '\b', f: '\f', n: '\n', r: '\r', t: '\t' }
          out += escapes[next] ?? next
          i += 2
        }
      } else if (ch === '"') {
        i += 1
        return out
      } else {
        out += ch
        i += 1
      }
    }
    return out
  }

  while (i < len) {
    skipWhitespace()
    if (i >= len) break
    const ch = rawText[i]
    const top = stack[stack.length - 1]

    if (ch === '{') {
      if (top && top.type === 'object' && top.expecting === 'value') {
        top.expecting = 'commaOrEnd'
      }
      stack.push({ type: 'object', keys: new Set(), expecting: 'keyOrEnd', path: top?.currentKey ? [...top.path, top.currentKey] : [...(top?.path ?? [])] })
      i += 1
    } else if (ch === '}') {
      stack.pop()
      i += 1
    } else if (ch === '[') {
      if (top && top.type === 'object' && top.expecting === 'value') {
        top.expecting = 'commaOrEnd'
      }
      stack.push({ type: 'array', path: top?.currentKey ? [...top.path, top.currentKey] : [...(top?.path ?? [])] })
      i += 1
    } else if (ch === ']') {
      stack.pop()
      i += 1
    } else if (ch === ':') {
      if (top && top.type === 'object') {
        top.expecting = 'value'
      }
      i += 1
    } else if (ch === ',') {
      if (top && top.type === 'object') {
        top.expecting = 'keyOrEnd'
        top.currentKey = undefined
      }
      i += 1
    } else if (ch === '"') {
      const str = readString()
      if (top && top.type === 'object' && top.expecting === 'keyOrEnd') {
        if (top.keys.has(str)) {
          const fullPath = top.path.length > 0 ? `${top.path.join('.')}.${str}` : str
          duplicates.push(fullPath)
        } else {
          top.keys.add(str)
        }
        top.currentKey = str
        top.expecting = 'colon'
      } else if (top && top.type === 'object' && top.expecting === 'value') {
        top.expecting = 'commaOrEnd'
      }
    } else {
      // number, boolean, null
      while (i < len && !' \t\n\r,]}:'.includes(rawText[i])) {
        i += 1
      }
      if (top && top.type === 'object' && top.expecting === 'value') {
        top.expecting = 'commaOrEnd'
      }
    }
  }

  return duplicates
}

function collectTextsAndParams(value, key, locale, errors) {
  const texts = []
  const params = new Set()

  if (typeof value === 'string') {
    if (value.trim().length === 0) {
      errors.push(`[${locale}] "${key}" must not be an empty string`)
    }
    texts.push(value)
  } else if (Array.isArray(value)) {
    if (value.length === 0) {
      errors.push(`[${locale}] "${key}" variant array must not be empty`)
    }
    for (const block of value) {
      if (!block || typeof block !== 'object' || !block.match || typeof block.match !== 'object') {
        errors.push(`[${locale}] "${key}" contains invalid Message Format v4 variant block`)
        continue
      }
      if (Array.isArray(block.declarations)) {
        for (const decl of block.declarations) {
          if (typeof decl === 'string') {
            const m = INPUT_DECLARATION_RE.exec(decl.trim())
            if (m) params.add(m[1])
          }
        }
      }
      const entries = Object.entries(block.match)
      if (entries.length === 0) {
        errors.push(`[${locale}] "${key}" variant match must not be empty`)
      }
      for (const [matchKey, pattern] of entries) {
        if (typeof pattern !== 'string' || pattern.trim().length === 0) {
          errors.push(`[${locale}] "${key}" variant "${matchKey}" must be a non-empty string`)
        } else {
          texts.push(pattern)
        }
      }
    }
  } else {
    errors.push(`[${locale}] "${key}" has unsupported value type "${typeof value}"`)
  }

  for (const text of texts) {
    if (VUE_I18N_PLURAL_PIPE_RE.test(text)) {
      errors.push(`[${locale}] "${key}" contains residual vue-i18n plural pipe syntax (" | ")`)
    }
    if (VUE_I18N_LITERAL_ESCAPE_RE.test(text)) {
      errors.push(`[${locale}] "${key}" contains residual vue-i18n literal escape (e.g. {'@'})`)
    }
    if (VUE_I18N_LINKED_MSG_RE.test(text)) {
      errors.push(`[${locale}] "${key}" contains residual vue-i18n linked message syntax ("@:")`)
    }
    for (const match of text.matchAll(PLACEHOLDER_RE)) {
      params.add(match[1])
    }
  }

  return [...params].sort()
}

export function checkMessagesDir(messagesDir, locales = DEFAULT_LOCALES) {
  const errors = []
  const parsedByLocale = new Map()
  const keySets = new Map()
  const paramsByLocale = new Map()

  for (const locale of locales) {
    const filePath = path.join(messagesDir, `${locale}.json`)
    if (!fs.existsSync(filePath)) {
      errors.push(`Missing locale file: ${filePath}`)
      continue
    }

    const rawText = fs.readFileSync(filePath, 'utf8')
    const duplicates = findDuplicateJsonKeys(rawText)
    for (const dup of duplicates) {
      errors.push(`[${locale}] Duplicate JSON key: "${dup}"`)
    }

    let parsed
    try {
      parsed = JSON.parse(rawText)
    } catch (err) {
      errors.push(`[${locale}] Invalid JSON: ${err instanceof Error ? err.message : String(err)}`)
      continue
    }

    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      errors.push(`[${locale}] Root JSON value must be an object`)
      continue
    }

    parsedByLocale.set(locale, parsed)
    const keys = new Set()
    const paramMap = new Map()

    for (const [key, value] of Object.entries(parsed)) {
      if (key === '$schema') continue
      keys.add(key)
      if (!JS_IDENTIFIER_RE.test(key)) {
        errors.push(`[${locale}] Key "${key}" is not a valid JS identifier`)
      }
      const params = collectTextsAndParams(value, key, locale, errors)
      paramMap.set(key, params)
    }

    keySets.set(locale, keys)
    paramsByLocale.set(locale, paramMap)
  }

  const baseLocale = locales[0]
  const baseKeys = keySets.get(baseLocale)
  const baseParams = paramsByLocale.get(baseLocale)

  if (baseKeys?.size === 0) {
    errors.push(`[${baseLocale}] Catalog has no messages: ${messagesDir}`)
  }

  if (baseKeys && baseParams) {
    for (const locale of locales.slice(1)) {
      const otherKeys = keySets.get(locale)
      const otherParams = paramsByLocale.get(locale)
      if (!otherKeys || !otherParams) continue

      for (const key of baseKeys) {
        if (!otherKeys.has(key)) {
          errors.push(`[${locale}] Missing key "${key}" (present in ${baseLocale})`)
        }
      }
      for (const key of otherKeys) {
        if (!baseKeys.has(key)) {
          errors.push(`[${locale}] Extra key "${key}" (not present in ${baseLocale})`)
        }
      }
      for (const key of baseKeys) {
        if (!otherKeys.has(key)) continue
        const expected = baseParams.get(key) ?? []
        const actual = otherParams.get(key) ?? []
        if (expected.length !== actual.length || expected.some((p, idx) => p !== actual[idx])) {
          errors.push(
            `[${locale}] Parameter mismatch for "${key}": expected [${expected.join(', ')}] (${baseLocale}), got [${actual.join(', ')}]`,
          )
        }
      }
    }
  }

  return {
    ok: errors.length === 0,
    errors,
    keyCount: baseKeys?.size ?? 0,
  }
}

function main() {
  const args = process.argv.slice(2)
  const dirFlagIdx = args.indexOf('--dir')
  const scriptDir = path.dirname(fileURLToPath(import.meta.url))
  const defaultMessagesDir = path.resolve(scriptDir, '../apps/web/messages')
  const targetDir = dirFlagIdx !== -1 && args[dirFlagIdx + 1]
    ? path.resolve(process.cwd(), args[dirFlagIdx + 1])
    : defaultMessagesDir

  const result = checkMessagesDir(targetDir)
  if (!result.ok) {
    console.error(`[i18n:check] Failed with ${result.errors.length} error(s):`)
    for (const err of result.errors.slice(0, 50)) {
      console.error(`  - ${err}`)
    }
    if (result.errors.length > 50) {
      console.error(`  ... and ${result.errors.length - 50} more`)
    }
    process.exit(1)
  }

  console.log(`[i18n:check] Passed (${DEFAULT_LOCALES.join('/')}, ${result.keyCount} keys each).`)
}

const isMain = process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
if (isMain) {
  main()
}
