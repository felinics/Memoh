import { record } from './workspace'

export const WORKBENCH_KEY = 'memoh:workbench:v1'

export function chatSession(layout: Record<string, unknown>, botId: string, tabId: string) {
  const tabs = record(record(record(layout[botId]).workbench).tabs)
  const tab = record(tabs[tabId])
  const target = record(tab.target)
  if (tab.id !== tabId || target.kind !== 'chat') return undefined
  if (target.sessionId === null) return null
  return typeof target.sessionId === 'string' && target.sessionId.trim() ? target.sessionId.trim() : undefined
}

export function activeChatTab(layout: Record<string, unknown>, botId: string): string | undefined {
  const workbench = record(record(layout[botId]).workbench)
  const groupId = workbench.activeGroupId
  if (workbench.version !== 1 || typeof groupId !== 'string' || !groupId) return
  const nodes = [workbench.root]
  while (nodes.length) {
    const node = record(nodes.pop())
    if (node.kind === 'split') nodes.push(node.first, node.second)
    if (node.kind !== 'group' || node.id !== groupId) continue
    return typeof node.activeTabId === 'string' && Array.isArray(node.tabIds) && node.tabIds.includes(node.activeTabId)
      ? node.activeTabId
      : undefined
  }
}
