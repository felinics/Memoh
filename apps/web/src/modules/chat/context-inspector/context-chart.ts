// Ported from 1.0 (bd3fb57f1), context-categories, context-groups and context-waffle.
import type { ContextLifecycleSnapshot } from './ContextLifecycleDialog'

export type ContextGroupId = 'instructions' | 'tools' | 'conversation'

export interface ContextGroup {
  id: ContextGroupId
  tokens: number
  colorClass: string
}

const GROUP_COLOR: Record<ContextGroupId, string> = {
  instructions: 'bg-chart-2',
  tools: 'bg-chart-3',
  conversation: 'bg-chart-1',
}

const GROUP_ORDER: ContextGroupId[] = ['instructions', 'tools', 'conversation']

const GROUP_BY_KIND: Record<string, ContextGroupId> = {
  system_prompt: 'instructions',
  system_policy: 'instructions',
  bot_identity: 'instructions',
  platform_identity: 'instructions',
  workspace_instruction: 'instructions',
  tool_usage: 'tools',
  skills_catalog: 'tools',
  memory_recall: 'conversation',
  conversation_summary: 'conversation',
  conversation_event: 'conversation',
  current_user_message: 'conversation',
  attachment_ref: 'conversation',
  native_image: 'conversation',
  runtime_context: 'conversation',
  hook_context: 'conversation',
}

export function turnComposition(snapshot?: ContextLifecycleSnapshot) {
  const totals = { instructions: 0, tools: 0, conversation: 0 }
  for (const entry of snapshot?.breakdown ?? []) {
    const id = GROUP_BY_KIND[entry.kind ?? ''] ?? 'conversation'
    totals[id] += entry.token_estimate ?? 0
  }
  totals.tools += snapshot?.tool_defs?.reduce((sum, tool) => sum + (tool.token_estimate ?? 0), 0)
    || snapshot?.budget_plan?.tool_defs_cost || 0
  const groups = GROUP_ORDER
    .map(id => ({ id, tokens: totals[id], colorClass: GROUP_COLOR[id] }))
    .filter(group => group.tokens > 0)
  const tokens = groups.reduce((sum, group) => sum + group.tokens, 0)
    || snapshot?.counts?.token_estimate || 0
  return { groups, tokens }
}

export function contextPressureToneClass(percent: number, kind: 'text' | 'bg'): string {
  if (percent >= 90) return kind === 'text' ? 'text-danger' : 'bg-danger'
  if (percent >= 70) return kind === 'text' ? 'text-status-warning' : 'bg-status-warning'
  return kind === 'text' ? 'text-ink' : 'bg-ink'
}

export function formatTokenCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}

const TOTAL_CELLS = 100

// Split the used cells across groups by largest remainder, giving every
// present group at least one cell so a small share never disappears. When
// there are fewer cells than groups (a large window barely used), the cells
// go to the largest groups so every colour still matches the legend.
export function contextCells(percent: number, groups: ContextGroup[]) {
  const raw = Math.min(TOTAL_CELLS, Math.max(0, percent))
  const used = raw > 0 ? Math.max(1, Math.round(raw)) : 0
  const result: string[] = []
  const largest = new Set([...groups].sort((a, b) => b.tokens - a.tokens).slice(0, used))
  const present = groups.filter(group => largest.has(group))
  const total = present.reduce((sum, group) => sum + group.tokens, 0)

  if (!present.length || total <= 0) {
    const fill = contextPressureToneClass(percent, 'bg')
    for (let i = 0; i < used; i++) result.push(fill)
  } else {
    const spare = used - present.length
    const shares = present.map(group => (group.tokens / total) * spare)
    const counts = shares.map(share => 1 + Math.floor(share))
    let left = used - counts.reduce((sum, n) => sum + n, 0)
    const order = shares
      .map((share, index) => ({ index, rest: share - Math.floor(share) }))
      .sort((a, b) => b.rest - a.rest)
    for (const { index } of order) {
      if (left <= 0) break
      counts[index]!++
      left--
    }
    present.forEach((group, index) => {
      for (let i = 0; i < counts[index]!; i++) result.push(group.colorClass)
    })
  }

  while (result.length < TOTAL_CELLS) result.push('bg-ink/5')
  return result
}
