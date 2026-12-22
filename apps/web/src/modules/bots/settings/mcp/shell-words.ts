export function splitShellWords(input: string): string[] {
  const tokens: string[] = []
  let current = ''
  let quote: '"' | '\'' | null = null
  let escaped = false
  let started = false

  for (const ch of input) {
    if (escaped) {
      current += ch
      escaped = false
      started = true
      continue
    }
    if (ch === '\\' && quote !== '\'') {
      escaped = true
      started = true
      continue
    }
    if (quote) {
      if (ch === quote) {
        quote = null
      } else {
        current += ch
      }
      continue
    }
    if (ch === '"' || ch === '\'') {
      quote = ch
      started = true
      continue
    }
    if (/\s/.test(ch)) {
      if (started) {
        tokens.push(current)
        current = ''
        started = false
      }
      continue
    }
    current += ch
    started = true
  }
  if (escaped) current += '\\'
  if (started) tokens.push(current)
  return tokens
}

export function quoteShellWord(value: string): string {
  if (value === '') return '\'\''
  if (!/[\s'"\\$&;|<>*?()[\]{}!`#]/.test(value)) return value
  return `'${value.replace(/'/g, '\'\\\'\'')}'`
}

export function joinShellWords(command: string, args: readonly string[]): string {
  const token = command.trim()
  const words = token === '' ? [] : splitShellWords(token)
  const isLegacyWholeLine =
    args.length === 0
    && words.length > 1
    && !/[/\\]/.test(words[0] ?? '')
    && words.slice(1).some((w) => w.startsWith('-') || !/[/\\]/.test(w))
  const rendered = token === '' || isLegacyWholeLine ? token : quoteShellWord(token)
  return [rendered, ...args.map(quoteShellWord)].filter((s) => s !== '').join(' ')
}
