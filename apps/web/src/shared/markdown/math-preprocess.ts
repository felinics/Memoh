import { isFenceClose, parseFenceOpen, type OpenFence } from './fence'

/**
 * Code-aware Markdown math preprocessor for Streamdown + remark-math (`singleDollarTextMath: true`).
 *
 * 1. Preserves CommonMark fenced code blocks and inline code spans untouched.
 * 2. Converts LaTeX delimiters `\[...\]` -> display `$$...$$` and `\(...\)` -> inline `$...$`
 *    (remark-math only parses `$` / `$$`).
 * 3. Protects currency single dollars (e.g. `$1300 to $1950.50`, `US$3-$6/mo`) using Pandoc's
 *    `tex_math_dollars` boundary rules while keeping real inline math (e.g. `$< 16.67,\text{ms}$`)
 *    active for KaTeX.
 */

const WS_RE = /\s/
const DIGIT_RE = /[0-9]/
const CURRENCY_PREFIX_RE = /(?:US|HK|NT|CA|AU|NZ|SG|MX|AR|CL|CO|TW)$/i
const PROSE_NON_MATH_RE = /[\u3400-\u9fff\u3000-\u303f\uff00-\uffef\u2013\u2014]/
const MATH_SIGNAL_RE = /[\\=<>^_+\-*/|{}]/

function isWhitespace(ch: string | undefined): boolean {
  return ch !== undefined && WS_RE.test(ch)
}

function isDigit(ch: string | undefined): boolean {
  return ch !== undefined && DIGIT_RE.test(ch)
}

function isCurrencyPrefix(source: string, dollarIndex: number): boolean {
  if (dollarIndex < 2) return false
  return CURRENCY_PREFIX_RE.test(source.slice(Math.max(0, dollarIndex - 2), dollarIndex))
}

function findInlineCodeClose(source: string, start: number, tickCount: number): number {
  const run = '`'.repeat(tickCount)
  let pos = start + tickCount
  while (pos < source.length) {
    const idx = source.indexOf(run, pos)
    if (idx < 0) return -1
    if (source[idx - 1] !== '`' && source[idx + tickCount] !== '`') {
      return idx
    }
    pos = idx + tickCount
  }
  return -1
}

function findEscapedPairEnd(
  source: string,
  start: number,
  closeChar: string,
  allowBlankLine: boolean,
): number {
  let i = start
  while (i < source.length) {
    const ch = source[i]
    if (!allowBlankLine && ch === '\n' && source[i + 1] === '\n') {
      return -1
    }
    if (ch === '\\') {
      if (source[i + 1] === closeChar) {
        return i
      }
      i += 2
      continue
    }
    i += 1
  }
  return -1
}

function findSingleDollarMathClose(source: string, openIndex: number): number {
  const afterOpen = source[openIndex + 1]
  if (!afterOpen || isWhitespace(afterOpen) || afterOpen === '$') return -1
  if (isCurrencyPrefix(source, openIndex)) return -1

  let i = openIndex + 1
  while (i < source.length) {
    const ch = source[i]
    if (ch === '\n' && source[i + 1] === '\n') return -1
    if (ch === '\\') {
      i += 2
      continue
    }
    if (ch === '`') {
      return -1
    }
    if (ch === '$') {
      if (source[i + 1] === '$') {
        return -1
      }
      const beforeClose = source[i - 1]
      const afterClose = source[i + 1]
      if (isWhitespace(beforeClose) || isDigit(afterClose)) {
        return -1
      }
      const inner = source.slice(openIndex + 1, i)
      // Reject prose spans starting with a currency digit followed by CJK/dashes without math syntax
      if (isDigit(inner[0]) && PROSE_NON_MATH_RE.test(inner) && !MATH_SIGNAL_RE.test(inner)) {
        return -1
      }
      return i
    }
    i += 1
  }
  return -1
}

function preprocessProseChunk(chunk: string): string {
  if (!chunk.includes('$') && !chunk.includes('\\(') && !chunk.includes('\\[')) {
    return chunk
  }

  const out: string[] = []
  let cursor = 0
  let i = 0

  while (i < chunk.length) {
    const ch = chunk[i]!

    // Inline code spans stay verbatim
    if (ch === '`') {
      let ticks = 1
      while (chunk[i + ticks] === '`') ticks += 1
      const close = findInlineCodeClose(chunk, i, ticks)
      i = close >= 0 ? close + ticks : i + ticks
      continue
    }

    // Backslash escapes & LaTeX \(...\) / \[...\] delimiters
    if (ch === '\\') {
      const next = chunk[i + 1]
      if (next === '[') {
        const end = findEscapedPairEnd(chunk, i + 2, ']', true)
        if (end >= 0) {
          const inner = chunk.slice(i + 2, end).trim()
          if (inner.length > 0) {
            const prevChar = i > 0 ? chunk[i - 1] : '\n'
            const nextChar = chunk[end + 2]
            const prefix = prevChar === '\n' ? '' : '\n'
            const suffix = nextChar === undefined || nextChar === '\n' ? '' : '\n'
            if (cursor < i) out.push(chunk.slice(cursor, i))
            out.push(`${prefix}$$\n${inner}\n$$${suffix}`)
            i = end + 2
            cursor = i
            continue
          }
        }
      } else if (next === '(') {
        const end = findEscapedPairEnd(chunk, i + 2, ')', false)
        if (end >= 0) {
          const inner = chunk.slice(i + 2, end).trim()
          if (inner.length > 0) {
            if (cursor < i) out.push(chunk.slice(cursor, i))
            out.push(`$${inner}$`)
            i = end + 2
            cursor = i
            continue
          }
        }
      }
      i += 2
      continue
    }

    // Double-dollar display math: normalize standalone single-line `$$...$$` blocks to
    // `$$\n...\n$$` so remark-math renders `.katex-display`, otherwise keep verbatim.
    if (ch === '$' && chunk[i + 1] === '$') {
      let j = i + 2
      let found = -1
      while (j < chunk.length) {
        if (chunk[j] === '\\') {
          j += 2
          continue
        }
        if (chunk[j] === '$' && chunk[j + 1] === '$') {
          found = j
          break
        }
        j += 1
      }
      if (found >= 0) {
        const rawInner = chunk.slice(i + 2, found)
        const inner = rawInner.trim()
        if (inner.length > 0 && !rawInner.includes('\n')) {
          const lineStart = i > 0 ? chunk.lastIndexOf('\n', i - 1) + 1 : 0
          const beforeOnLine = chunk.slice(lineStart, i)
          const lineEndRaw = chunk.indexOf('\n', found + 2)
          const lineEnd = lineEndRaw >= 0 ? lineEndRaw : chunk.length
          const afterOnLine = chunk.slice(found + 2, lineEnd)
          if (/^[ \t]*$/.test(beforeOnLine) && /^[ \t\r]*$/.test(afterOnLine)) {
            if (cursor < i) out.push(chunk.slice(cursor, i))
            out.push(`$$\n${beforeOnLine}${inner}\n${beforeOnLine}$$`)
            i = found + 2
            cursor = i
            continue
          }
        }
      }
      i = found >= 0 ? found + 2 : i + 2
      continue
    }

    // Single `$`: keep if valid Pandoc inline math, else escape as `\$`
    if (ch === '$') {
      const close = findSingleDollarMathClose(chunk, i)
      if (close >= 0) {
        i = close + 1
      } else {
        if (cursor < i) out.push(chunk.slice(cursor, i))
        out.push('\\$')
        i += 1
        cursor = i
      }
      continue
    }

    i += 1
  }

  if (cursor === 0) return chunk
  if (cursor < chunk.length) out.push(chunk.slice(cursor))
  return out.join('')
}

/**
 * Preprocess Markdown while leaving CommonMark fenced code blocks untouched.
 */
export function preprocessMarkdownMath(source: string): string {
  if (!source.includes('$') && !source.includes('\\(') && !source.includes('\\[')) {
    return source
  }

  const lines = source.split('\n')
  const result: string[] = []
  let proseBuffer: string[] = []
  let openFence: OpenFence | null = null

  const flushProse = () => {
    if (proseBuffer.length === 0) return
    result.push(preprocessProseChunk(proseBuffer.join('\n')))
    proseBuffer = []
  }

  for (const line of lines) {
    if (openFence) {
      result.push(line)
      if (isFenceClose(line, openFence)) {
        openFence = null
      }
      continue
    }

    const fence = parseFenceOpen(line)
    if (fence) {
      flushProse()
      openFence = fence
      result.push(line)
      continue
    }

    proseBuffer.push(line)
  }

  flushProse()
  return result.join('\n')
}
