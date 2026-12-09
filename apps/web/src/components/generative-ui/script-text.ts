import { h, type VNode, type VNodeChild } from 'vue'
import { splitScriptRuns } from '@/utils/script-runs'

/**
 * Splits mixed CJK / Latin text into `.chat-cjk` and `.chat-latin` spans — the
 * exact same per-script wrapper `md-text.vue` emits for chat prose — so inline
 * Generative UI blocks match surrounding chat paragraphs in both CJK and Latin
 * weight/size instead of applying one uniform numeric weight across scripts.
 */
export function renderScriptText(raw: unknown): string | VNode[] {
  const str = raw === null || raw === undefined ? '' : String(raw)
  if (!str) return ''
  const runs = splitScriptRuns(str)
  if (runs.length === 0) return str
  return runs.map((run, idx) =>
    h(
      'span',
      {
        key: idx,
        class: run.script === 'cjk' ? 'chat-cjk' : 'chat-latin',
      },
      run.text,
    ),
  )
}

export function GenUiScriptText(props: { text?: string | number | null }): VNodeChild {
  return renderScriptText(props.text)
}
