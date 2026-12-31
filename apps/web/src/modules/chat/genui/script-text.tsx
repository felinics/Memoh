// Port of the 1.0 script runs and paired type weights (31758ab9, utils/script-runs.ts and style.css).
type ScriptRun = { script: 'cjk' | 'latin'; text: string }

// Han, kana, and the CJK compatibility/extension blocks.
const CJK = /[\u2E80-\u2FDF\u3040-\u30FF\u3400-\u4DBF\u4E00-\u9FFF\uF900-\uFAFF\uFF66-\uFF9F]/
// CJK punctuation + fullwidth forms ride WITH the CJK run (a fullwidth comma is a
// CJK glyph visually), so they take the CJK weight rather than splitting a run.
const CJK_PUNCT = /[\u3000-\u303F\uFF01-\uFF60\uFFE0-\uFFEF]/
// Latin letters + digits anchor a Latin run.
const LATIN = /[A-Za-z0-9]/

function classOf(ch: string): 'cjk' | 'latin' | 'neutral' {
  if (CJK.test(ch) || CJK_PUNCT.test(ch)) return 'cjk'
  if (LATIN.test(ch)) return 'latin'
  // Spaces, ASCII punctuation, emoji, symbols — no script of their own.
  return 'neutral'
}

// Neutral chars (spaces, punctuation, emoji) attach to the run already in
// progress so we don't shatter "Hello, world." into fragments; leading neutrals
// before any scripted char wait in `lead` and join the first real run. All
// characters are preserved in order, so joining the runs' text reproduces the
// input exactly (newlines/spaces included — safe under white-space: pre-wrap).
function splitScriptRuns(text: string): ScriptRun[] {
  if (!text) return []
  const runs: ScriptRun[] = []
  let script: 'cjk' | 'latin' | null = null
  let buf = ''
  let lead = ''
  // Iterate by code point so surrogate-pair emoji classify as one neutral char.
  for (const ch of text) {
    const c = classOf(ch)
    if (c === 'neutral') {
      if (script === null) lead += ch
      else buf += ch
      continue
    }
    if (script === null) {
      script = c
      buf = lead + ch
      lead = ''
    } else if (c === script) {
      buf += ch
    } else {
      runs.push({ script, text: buf })
      script = c
      buf = ch
    }
  }
  if (script === null) {
    // All-neutral runs inherit the Latin tier.
    if (lead) runs.push({ script: 'latin', text: lead })
  } else {
    runs.push({ script, text: buf })
  }
  return runs
}

const WEIGHTS = {
  body: { cjk: 350, latin: 420 },
  medium: { cjk: 430, latin: 500 },
  heading: { cjk: 450, latin: 520 },
} as const

export function renderScriptText(raw: unknown, tier: keyof typeof WEIGHTS = 'body') {
  if (raw == null || raw === '') return ''
  return splitScriptRuns(String(raw)).map(({ script, text }, index) => (
    <span
      key={index}
      className={script === 'cjk' ? 'chat-cjk' : 'chat-latin text-[0.9375em] tracking-[0.005em]'}
      style={{ fontWeight: WEIGHTS[tier][script] }}
    >
      {text}
    </span>
  ))
}
