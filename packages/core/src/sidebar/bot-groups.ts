import { arrayMove } from './utils'

export interface BotGroup {
  readonly id: string
  readonly name: string
  readonly botIds: readonly string[]
  readonly collapsed?: boolean
}

export interface BotGroupProjection {
  readonly id: string
  readonly name: string
  readonly botIds: readonly string[]
  readonly collapsed: boolean
}

export interface BotGroupsProjection {
  /** True when at least one non-empty custom group exists. */
  readonly isGrouped: boolean
  readonly groups: readonly BotGroupProjection[]
  /** Populated only when `isGrouped` is true. */
  readonly unassignedBotIds: readonly string[]
  /** Populated with all bots in order when `isGrouped` is false. */
  readonly flatBotIds: readonly string[]
}

export interface CreateBotGroupOptions {
  readonly id: string
  readonly name: string
  readonly collapsed?: boolean
}

export interface BotGroupsChangeResult {
  readonly groups: readonly BotGroup[]
  readonly changed: boolean
}

/**
 * Enforces all Memoh 1.5 bot-group invariants:
 * - Single-ownership deduplication (a botId appears in at most one group, first wins)
 * - Optional filtering against a known set of valid botIds
 * - Automatic dissolution of empty custom groups
 */
export function normalizeBotGroups(
  groups: readonly BotGroup[],
  knownBotIds?: ReadonlySet<string>,
): BotGroup[] {
  const seenBotIds = new Set<string>()
  const seenGroupIds = new Set<string>()
  const normalized: BotGroup[] = []

  for (const group of groups) {
    const id = group.id.trim()
    if (!id || seenGroupIds.has(id)) continue
    seenGroupIds.add(id)

    const botIds: string[] = []
    for (const rawBotId of group.botIds) {
      const botId = rawBotId.trim()
      if (!botId || seenBotIds.has(botId)) continue
      if (knownBotIds && !knownBotIds.has(botId)) continue
      seenBotIds.add(botId)
      botIds.push(botId)
    }

    if (botIds.length === 0) continue

    normalized.push({
      id,
      name: group.name.trim() || group.name,
      botIds,
      ...(group.collapsed ? { collapsed: true } : {}),
    })
  }

  return normalized
}

/**
 * Projects raw custom groups against the authoritative ordered bot ID list:
 * - 0 custom groups -> flat mode (`isGrouped: false`, `unassignedBotIds: []`)
 * - >= 1 custom groups -> grouped mode (`isGrouped: true`, ungrouped bots go into `unassignedBotIds`)
 */
export function projectBotGroups(
  groups: readonly BotGroup[],
  orderedBotIds: readonly string[],
): BotGroupsProjection {
  const uniqueBotIds: string[] = []
  const knownBotIds = new Set<string>()
  for (const rawId of orderedBotIds) {
    const id = rawId.trim()
    if (!id || knownBotIds.has(id)) continue
    knownBotIds.add(id)
    uniqueBotIds.push(id)
  }

  const normalized = normalizeBotGroups(groups, knownBotIds)
  if (normalized.length === 0) {
    return {
      isGrouped: false,
      groups: [],
      unassignedBotIds: [],
      flatBotIds: uniqueBotIds,
    }
  }

  const groupedBotIds = new Set<string>()
  const projectedGroups: BotGroupProjection[] = normalized.map((group) => {
    for (const botId of group.botIds) groupedBotIds.add(botId)
    return {
      id: group.id,
      name: group.name,
      botIds: group.botIds,
      collapsed: Boolean(group.collapsed),
    }
  })

  const unassignedBotIds = uniqueBotIds.filter((id) => !groupedBotIds.has(id))

  return {
    isGrouped: true,
    groups: projectedGroups,
    unassignedBotIds,
    flatBotIds: [],
  }
}

/**
 * Merges two bots into a newly created group (home-screen folder merge).
 * Both bots are detached from any previous groups; empty source groups auto-dissolve.
 */
export function mergeBotsIntoGroup(
  groups: readonly BotGroup[],
  sourceBotId: string,
  targetBotId: string,
  options: CreateBotGroupOptions,
): BotGroup[] {
  const source = sourceBotId.trim()
  const target = targetBotId.trim()
  const groupId = options.id.trim()
  if (!source || !target || source === target || !groupId) {
    return normalizeBotGroups(groups)
  }

  const withoutPair = groups.map((group) => ({
    ...group,
    botIds: group.botIds.filter((id) => id !== source && id !== target),
  }))

  const newGroup: BotGroup = {
    id: groupId,
    name: options.name.trim() || options.name,
    botIds: [target, source],
    ...(options.collapsed ? { collapsed: true } : {}),
  }

  return normalizeBotGroups([...withoutPair, newGroup])
}

/**
 * Creates a new custom group containing a single bot, detaching it from any previous group.
 */
export function createGroupWithBot(
  groups: readonly BotGroup[],
  botId: string,
  options: CreateBotGroupOptions,
): BotGroup[] {
  const bid = botId.trim()
  const groupId = options.id.trim()
  if (!bid || !groupId) return normalizeBotGroups(groups)

  const detached = groups.map((group) => ({
    ...group,
    botIds: group.botIds.filter((id) => id !== bid),
  }))

  const newGroup: BotGroup = {
    id: groupId,
    name: options.name.trim() || options.name,
    botIds: [bid],
    ...(options.collapsed ? { collapsed: true } : {}),
  }

  return normalizeBotGroups([...detached, newGroup])
}

/**
 * Moves a bot into an existing target group at an optional insertion index.
 * Detaches the bot from its previous group and dissolves any emptied group.
 */
export function moveBotToGroup(
  groups: readonly BotGroup[],
  botId: string,
  targetGroupId: string,
  targetIndex?: number,
): BotGroup[] {
  const bid = botId.trim()
  const gid = targetGroupId.trim()
  if (!bid || !gid) return normalizeBotGroups(groups)

  const hasTarget = groups.some((group) => group.id === gid)
  if (!hasTarget) return normalizeBotGroups(groups)

  const updated = groups.map((group) => {
    const filtered = group.botIds.filter((id) => id !== bid)
    if (group.id !== gid) {
      return { ...group, botIds: filtered }
    }
    const nextBotIds = [...filtered]
    if (targetIndex === undefined || targetIndex < 0 || targetIndex >= nextBotIds.length) {
      nextBotIds.push(bid)
    } else {
      nextBotIds.splice(targetIndex, 0, bid)
    }
    return { ...group, botIds: nextBotIds }
  })

  return normalizeBotGroups(updated)
}

/**
 * Detaches a bot from its custom group so it returns to Unassigned (or flat list if no groups remain).
 */
export function moveBotToUnassigned(
  groups: readonly BotGroup[],
  botId: string,
): BotGroup[] {
  const bid = botId.trim()
  if (!bid) return normalizeBotGroups(groups)

  return normalizeBotGroups(
    groups.map((group) => ({
      ...group,
      botIds: group.botIds.filter((id) => id !== bid),
    })),
  )
}

/**
 * Renames a custom group. Blank names are ignored.
 */
export function renameBotGroup(
  groups: readonly BotGroup[],
  groupId: string,
  name: string,
): BotGroup[] {
  const gid = groupId.trim()
  const nextName = name.trim()
  if (!gid || !nextName) return normalizeBotGroups(groups)

  return normalizeBotGroups(
    groups.map((group) => (group.id === gid ? { ...group, name: nextName } : group)),
  )
}

/**
 * Reorders custom groups by index.
 */
export function reorderBotGroups(
  groups: readonly BotGroup[],
  fromIndex: number,
  toIndex: number,
): BotGroup[] {
  const normalized = normalizeBotGroups(groups)
  return arrayMove(normalized, fromIndex, toIndex)
}

/**
 * Reorders a bot within its own custom group by index.
 */
export function reorderBotInGroup(
  groups: readonly BotGroup[],
  groupId: string,
  fromIndex: number,
  toIndex: number,
): BotGroup[] {
  const gid = groupId.trim()
  if (!gid) return normalizeBotGroups(groups)

  return normalizeBotGroups(
    groups.map((group) => {
      if (group.id !== gid) return group
      return {
        ...group,
        botIds: arrayMove(group.botIds, fromIndex, toIndex),
      }
    }),
  )
}

/**
 * Non-destructively dissolves a custom group. Member bots are kept and flow back to Unassigned/flat.
 */
export function ungroupBotGroup(
  groups: readonly BotGroup[],
  groupId: string,
): BotGroup[] {
  const gid = groupId.trim()
  if (!gid) return normalizeBotGroups(groups)

  return normalizeBotGroups(groups.filter((group) => group.id !== gid))
}

/**
 * Toggles or explicitly sets the collapsed state of a custom group.
 */
export function toggleBotGroupCollapsed(
  groups: readonly BotGroup[],
  groupId: string,
  collapsed?: boolean,
): BotGroup[] {
  const gid = groupId.trim()
  if (!gid) return normalizeBotGroups(groups)

  return normalizeBotGroups(
    groups.map((group) => {
      if (group.id !== gid) return group
      const nextCollapsed = collapsed ?? !group.collapsed
      return {
        ...group,
        ...(nextCollapsed ? { collapsed: true } : { collapsed: undefined }),
      }
    }),
  )
}

function groupsEqual(a: readonly BotGroup[], b: readonly BotGroup[]): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i += 1) {
    const ga = a[i]
    const gb = b[i]
    if (!ga || !gb) return false
    if (ga.id !== gb.id || ga.name !== gb.name || Boolean(ga.collapsed) !== Boolean(gb.collapsed)) {
      return false
    }
    if (ga.botIds.length !== gb.botIds.length) return false
    for (let j = 0; j < ga.botIds.length; j += 1) {
      if (ga.botIds[j] !== gb.botIds[j]) return false
    }
  }
  return true
}

/**
 * Prunes bot IDs that no longer exist in the authoritative full bot list.
 * Returns `changed: false` when no pruning was needed so callers avoid redundant writes.
 */
export function pruneBotGroups(
  groups: readonly BotGroup[],
  validBotIds: ReadonlySet<string>,
): BotGroupsChangeResult {
  const next = normalizeBotGroups(groups, validBotIds)
  return {
    groups: next,
    changed: !groupsEqual(groups, next),
  }
}

/**
 * Deterministically removes a single deleted bot from all groups and dissolves any emptied group.
 */
export function removeBotFromGroups(
  groups: readonly BotGroup[],
  botId: string,
): BotGroupsChangeResult {
  const next = moveBotToUnassigned(groups, botId)
  return {
    groups: next,
    changed: !groupsEqual(groups, next),
  }
}
