/**
 * CommonMark fenced code block helpers shared by math preprocessing and GenUI splitting.
 * Rejects backticks inside backtick info strings so inline spans like ```` ```foo``` ````
 * are never misclassified as unclosed fenced blocks.
 */

export interface OpenFence {
  readonly char: '`' | '~'
  readonly length: number
  readonly info: string
}

const FENCE_OPEN_RE = /^[ \t]{0,3}(`{3,}|~{3,})(.*)$/

export function parseFenceOpen(line: string): OpenFence | null {
  const match = FENCE_OPEN_RE.exec(line)
  if (!match) return null
  const run = match[1]!
  const char = run[0] as '`' | '~'
  const info = match[2] ?? ''
  // CommonMark §4.5: backtick code fence info strings cannot contain backtick characters.
  if (char === '`' && info.includes('`')) {
    return null
  }
  return {
    char,
    length: run.length,
    info: info.trim(),
  }
}

export function isFenceClose(line: string, fence: Pick<OpenFence, 'char' | 'length'>): boolean {
  let indent = 0
  while (indent < line.length && (line[indent] === ' ' || line[indent] === '\t')) {
    indent += 1
  }
  if (indent > 3) return false

  let count = 0
  while (indent + count < line.length && line[indent + count] === fence.char) {
    count += 1
  }
  if (count < fence.length) return false

  for (let i = indent + count; i < line.length; i += 1) {
    const ch = line[i]
    if (ch !== ' ' && ch !== '\t' && ch !== '\r') {
      return false
    }
  }
  return true
}
