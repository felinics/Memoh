import { getMessages, type Messages } from '@/infra/i18n'
import { formatChannelPlatformLabel } from '../labels'

export interface AclSourceScopeLike {
  readonly conversation_id?: string
  readonly conversation_type?: string
  readonly thread_id?: string
}

export interface AclRuleLike {
  readonly id?: string
  readonly action?: string
  readonly enabled?: boolean
  readonly effect?: string
  readonly channel_identity_id?: string
  readonly channel_identity_display_name?: string
  readonly channel_identity_avatar_url?: string
  readonly channel_subject_id?: string
  readonly channel_type?: string
  readonly subject_channel_type?: string
  readonly source_conversation_name?: string
  readonly source_conversation_avatar_url?: string
  readonly source_scope?: AclSourceScopeLike
  readonly description?: string
}

export interface ChannelManagerLike {
  readonly channel_identity_id?: string
  readonly channel_identity_display_name?: string
  readonly channel_identity_avatar_url?: string
  readonly channel_subject_id?: string
  readonly channel_type?: string
  readonly manage?: boolean
  readonly inherited?: boolean
  readonly has_override?: boolean
  readonly bound?: boolean
}

export interface ChannelIdentityLike {
  readonly id?: string
  readonly channel?: string
  readonly channel_subject_id?: string
  readonly display_name?: string
  readonly avatar_url?: string
}

export interface AclConversationCandidateLike {
  readonly channel?: string
  readonly conversation_id?: string
  readonly conversation_name?: string
  readonly conversation_avatar_url?: string
  readonly conversation_type?: string
  readonly thread_id?: string
  readonly last_observed_at?: string
  readonly route_id?: string
}

export interface ChannelMetaLike {
  readonly type?: string
  readonly display_name?: string
  readonly owner_only?: boolean
}

export interface MemberRow {
  readonly channelIdentityId: string
  readonly kind: 'identity' | 'group'
  readonly label: string
  readonly avatarUrl: string
  readonly channelType: string
  readonly conversationId?: string
  readonly chat: boolean
  readonly chatRuleId?: string
  readonly chatRuleIds: readonly string[]
  readonly manage: boolean
  readonly manageInherited: boolean
  readonly manageHasOverride: boolean
  readonly bound: boolean
}

export interface MemberLocalOverride {
  readonly chat?: boolean
  readonly manage?: boolean
}

export type ConversationKind = 'private' | 'group' | 'thread'
export type EffectiveAccess = 'everyone' | 'listed' | 'exceptListed' | 'nobody'

/** Stable synthetic row key for a group-target member; never collides with UUIDs. */
export function groupRowKey(channelType: string, conversationId: string): string {
  return `group:${channelType}:${conversationId}`
}

export function isPureIdentityRule(rule: AclRuleLike): boolean {
  const scope = rule.source_scope
  const hasScope = Boolean(scope?.conversation_type || scope?.conversation_id || scope?.thread_id)
  return Boolean(rule.channel_identity_id) && !rule.subject_channel_type && !hasScope
}

export function isPureGroupRule(rule: AclRuleLike): boolean {
  return (
    !rule.channel_identity_id &&
    Boolean(rule.subject_channel_type) &&
    rule.source_scope?.conversation_type === 'group' &&
    Boolean(rule.source_scope?.conversation_id) &&
    !rule.source_scope?.thread_id
  )
}

export function formatPlatformName(
  type: string | null | undefined,
  platformMetaByType: ReadonlyMap<string, ChannelMetaLike>,
  displayName?: string | null,
  m: Messages = getMessages(),
): string {
  const raw = type?.trim() ?? ''
  if (!raw) return ''
  const meta = platformMetaByType.get(raw)
  const known = formatChannelPlatformLabel(raw, m)
  if (known && known !== raw) return known
  const explicit = displayName?.trim() || meta?.display_name?.trim()
  return explicit || raw
}

export function buildExcludedChannelTypes(
  channelMetas: readonly ChannelMetaLike[],
): ReadonlySet<string> {
  const excluded = new Set<string>(['web'])
  for (const meta of channelMetas) {
    const type = meta.type?.trim()
    if (meta.owner_only && type) {
      excluded.add(type)
    }
  }
  return excluded
}

export function buildModeDescription(
  isBlacklistMode: boolean,
  channelMetas: readonly ChannelMetaLike[],
  platformMetaByType: ReadonlyMap<string, ChannelMetaLike>,
  m: Messages = getMessages(),
): string {
  const base = isBlacklistMode
    ? m.bots_access_blacklistModeDescription()
    : m.bots_access_whitelistModeDescription()
  const ownerOnly = channelMetas
    .filter((meta) => meta.owner_only && Boolean(meta.type?.trim()))
    .map((meta) => formatPlatformName(meta.type, platformMetaByType, meta.display_name, m))
  const scope =
    ownerOnly.length > 0
      ? m.bots_access_effective_scopeNoteWithExempt({
          channels: ownerOnly.join(m.bots_access_effective_listJoiner()),
        })
      : m.bots_access_effective_scopeNote()
  return m.bots_access_effective_modeWithScope({ mode: base, scope })
}

function ruleAppliesTo(rule: AclRuleLike, kind: ConversationKind): boolean {
  const type = rule.source_scope?.conversation_type
  return !type || type === kind
}

function ruleCoversEveryone(rule: AclRuleLike): boolean {
  return (
    !rule.channel_identity_id &&
    !rule.subject_channel_type &&
    !rule.source_scope?.conversation_id &&
    !rule.source_scope?.thread_id
  )
}

function effectiveAccessLabel(access: EffectiveAccess, m: Messages): string {
  switch (access) {
    case 'everyone':
      return m.bots_access_effective_everyone()
    case 'listed':
      return m.bots_access_effective_listed()
    case 'exceptListed':
      return m.bots_access_effective_exceptListed()
    case 'nobody':
      return m.bots_access_effective_nobody()
  }
}

export function computeEffectiveSummary(
  rules: readonly AclRuleLike[],
  defaultEffect: string,
  m: Messages = getMessages(),
): string {
  const isBlacklistMode = defaultEffect === 'allow'
  const overrideRules = rules.filter(
    (rule) =>
      rule.enabled !== false &&
      (!rule.action || rule.action === 'chat.trigger') &&
      Boolean(rule.effect) &&
      rule.effect !== defaultEffect,
  )

  // Without overrides, the mode description already covers every conversation.
  if (!overrideRules.length) return ''

  function effectiveAccessFor(kind: ConversationKind): EffectiveAccess {
    const applicable = overrideRules.filter((rule) => ruleAppliesTo(rule, kind))
    const wide = applicable.some(ruleCoversEveryone)
    if (isBlacklistMode) {
      if (wide) return 'nobody'
      return applicable.length > 0 ? 'exceptListed' : 'everyone'
    }
    if (wide) return 'everyone'
    return applicable.length > 0 ? 'listed' : 'nobody'
  }

  const kinds: ReadonlyArray<readonly [ConversationKind, string]> = [
    ['private', m.bots_access_privateConversationGroup()],
    ['group', m.bots_access_groupConversationGroup()],
    ['thread', m.bots_access_threadConversationGroup()],
  ]

  return kinds
    .map(([kind, label]) =>
      m.bots_access_effective_item({
        scope: label,
        access: effectiveAccessLabel(effectiveAccessFor(kind), m),
      }),
    )
    .join(m.bots_access_effective_separator())
}

interface MutableMemberRow {
  channelIdentityId: string
  kind: 'identity' | 'group'
  label: string
  avatarUrl: string
  channelType: string
  conversationId?: string
  chat: boolean
  chatRuleId?: string
  chatRuleIds: string[]
  chatRuleAnyEnabled: boolean
  manage: boolean
  manageInherited: boolean
  manageHasOverride: boolean
  bound: boolean
}

export function aggregateMemberRows(options: {
  readonly isBlacklistMode: boolean
  readonly managers: readonly ChannelManagerLike[]
  readonly identityChatRules: readonly AclRuleLike[]
  readonly groupRules: readonly AclRuleLike[]
  readonly identityCandidates: readonly ChannelIdentityLike[]
  readonly groupCandidates: readonly AclConversationCandidateLike[]
  readonly pendingIds: ReadonlySet<string>
  readonly pendingGroupRows: ReadonlyMap<string, MemberRow>
  readonly localOverrides: ReadonlyMap<string, MemberLocalOverride>
}): MemberRow[] {
  const {
    isBlacklistMode,
    managers,
    identityChatRules,
    groupRules,
    identityCandidates,
    groupCandidates,
    pendingIds,
    pendingGroupRows,
    localOverrides,
  } = options

  const byId = new Map<string, MutableMemberRow>()
  const ensure = (id: string): MutableMemberRow => {
    let row = byId.get(id)
    if (!row) {
      row = {
        channelIdentityId: id,
        kind: 'identity',
        label: id,
        avatarUrl: '',
        channelType: '',
        chat: isBlacklistMode,
        chatRuleIds: [],
        chatRuleAnyEnabled: false,
        manage: false,
        manageInherited: false,
        manageHasOverride: false,
        bound: false,
      }
      byId.set(id, row)
    }
    return row
  }

  for (const manager of managers) {
    const id = manager.channel_identity_id
    if (!id) continue
    const row = ensure(id)
    row.manage = manager.manage ?? false
    row.manageInherited = manager.inherited ?? false
    row.manageHasOverride = manager.has_override ?? false
    row.bound = manager.bound ?? false
    if (manager.channel_identity_display_name) {
      row.label = manager.channel_identity_display_name
    } else if (manager.channel_subject_id) {
      row.label = manager.channel_subject_id
    }
    if (manager.channel_identity_avatar_url) {
      row.avatarUrl = manager.channel_identity_avatar_url
    }
    if (manager.channel_type) {
      row.channelType = manager.channel_type
    }
  }

  for (const rule of identityChatRules) {
    const id = rule.channel_identity_id
    if (!id) continue
    const row = ensure(id)
    if (rule.id && !row.chatRuleIds.includes(rule.id)) {
      row.chatRuleIds.push(rule.id)
    }
    row.chatRuleId = row.chatRuleIds[0]
    const enabled = rule.enabled ?? true
    row.chatRuleAnyEnabled = row.chatRuleAnyEnabled || enabled
    row.chat = isBlacklistMode ? !row.chatRuleAnyEnabled : row.chatRuleAnyEnabled
    if (rule.channel_identity_display_name) {
      row.label = rule.channel_identity_display_name
    } else if (rule.channel_subject_id) {
      row.label = rule.channel_subject_id
    }
    if (rule.channel_identity_avatar_url) {
      row.avatarUrl = rule.channel_identity_avatar_url
    }
    if (rule.channel_type) {
      row.channelType = rule.channel_type
    }
  }

  for (const rule of groupRules) {
    const conversationId = rule.source_scope?.conversation_id
    if (!conversationId) continue
    const channelType = rule.subject_channel_type ?? rule.channel_type ?? ''
    const key = groupRowKey(channelType, conversationId)
    const row = ensure(key)
    row.kind = 'group'
    row.conversationId = conversationId
    row.channelType = channelType
    if (rule.id && !row.chatRuleIds.includes(rule.id)) {
      row.chatRuleIds.push(rule.id)
    }
    row.chatRuleId = row.chatRuleIds[0]
    const enabled = rule.enabled ?? true
    row.chatRuleAnyEnabled = row.chatRuleAnyEnabled || enabled
    row.chat = isBlacklistMode ? !row.chatRuleAnyEnabled : row.chatRuleAnyEnabled
    row.label = rule.source_conversation_name || conversationId
    if (rule.source_conversation_avatar_url) {
      row.avatarUrl = rule.source_conversation_avatar_url
    }
  }

  for (const id of pendingIds) {
    const existed = byId.has(id)
    const row = ensure(id)
    if (!existed) {
      row.chat = !isBlacklistMode
    }
  }

  for (const pendingGroupRow of pendingGroupRows.values()) {
    if (!byId.has(pendingGroupRow.channelIdentityId)) {
      const row = ensure(pendingGroupRow.channelIdentityId)
      Object.assign(row, {
        ...pendingGroupRow,
        chatRuleIds: [...pendingGroupRow.chatRuleIds],
        chatRuleAnyEnabled: !isBlacklistMode ? pendingGroupRow.chat : !pendingGroupRow.chat,
      })
    }
  }

  const groupInfoByKey = new Map<
    string,
    { readonly label: string; readonly avatarUrl: string; readonly channelType: string }
  >()
  for (const candidate of groupCandidates) {
    if (!candidate.conversation_id || !candidate.channel) continue
    groupInfoByKey.set(groupRowKey(candidate.channel, candidate.conversation_id), {
      label: candidate.conversation_name || candidate.conversation_id,
      avatarUrl: candidate.conversation_avatar_url ?? '',
      channelType: candidate.channel,
    })
  }

  const identityInfoById = new Map<
    string,
    { readonly label: string; readonly avatarUrl: string; readonly channelType: string }
  >()
  for (const candidate of identityCandidates) {
    if (!candidate.id) continue
    identityInfoById.set(candidate.id, {
      label: candidate.display_name || candidate.channel_subject_id || candidate.id,
      avatarUrl: candidate.avatar_url ?? '',
      channelType: candidate.channel ?? '',
    })
  }

  for (const row of byId.values()) {
    if (row.kind === 'group') {
      const info = groupInfoByKey.get(row.channelIdentityId)
      if (info) {
        if ((!row.label || row.label === row.conversationId) && info.label) {
          row.label = info.label
        }
        if (!row.avatarUrl) row.avatarUrl = info.avatarUrl
        if (!row.channelType) row.channelType = info.channelType
      }
      continue
    }

    if (!row.label || row.label === row.channelIdentityId || !row.avatarUrl || !row.channelType) {
      const info = identityInfoById.get(row.channelIdentityId)
      if (info) {
        if (!row.label || row.label === row.channelIdentityId) row.label = info.label
        if (!row.avatarUrl) row.avatarUrl = info.avatarUrl
        if (!row.channelType) row.channelType = info.channelType
      }
    }
  }

  for (const row of byId.values()) {
    const override = localOverrides.get(row.channelIdentityId)
    if (!override) continue
    if (override.chat !== undefined) row.chat = override.chat
    if (override.manage !== undefined) row.manage = override.manage
  }

  return [...byId.values()].sort((a, b) => a.label.localeCompare(b.label))
}

export function describeRuleTarget(
  rule: AclRuleLike,
  platformMetaByType: ReadonlyMap<string, ChannelMetaLike>,
  m: Messages = getMessages(),
): string {
  const platformType = rule.subject_channel_type || rule.channel_type
  const platform = platformType
    ? formatPlatformName(platformType, platformMetaByType, undefined, m)
    : ''
  const user =
    rule.channel_identity_display_name ||
    rule.channel_subject_id ||
    rule.channel_identity_id ||
    ''
  if (rule.subject_channel_type && rule.channel_identity_id) {
    return m.bots_access_platformUserTargetPreview({ platform, user: user || '?' })
  }
  if (rule.subject_channel_type) {
    return m.bots_access_platformTargetPreview({ platform })
  }
  if (rule.channel_identity_id) {
    return m.bots_access_userTargetPreview({ user: user || '?' })
  }
  return m.bots_access_subjectAllLabel()
}

export function ruleTargetFallback(
  rule: AclRuleLike,
  platformMetaByType: ReadonlyMap<string, ChannelMetaLike>,
  m: Messages = getMessages(),
): string {
  const label = describeRuleTarget(rule, platformMetaByType, m).trim()
  return label ? label.slice(0, 2).toUpperCase() : '?'
}

export function ruleScopePrefix(
  rule: AclRuleLike,
  m: Messages = getMessages(),
): string {
  const scope = rule.source_scope
  if (!scope?.conversation_type) return m.bots_access_chatScopeAny()
  switch (scope.conversation_type) {
    case 'private':
      return m.bots_access_privateConversationGroup()
    case 'group':
      return m.bots_access_groupConversationGroup()
    case 'thread':
      return m.bots_access_threadConversationGroup()
    default:
      return scope.conversation_type
  }
}

export function ruleScopeDetail(rule: AclRuleLike): string {
  const scope = rule.source_scope
  const conversationId = scope?.conversation_id?.trim()
  if (!conversationId) return ''
  const name = rule.source_conversation_name?.trim()
  const displayName = name ? `${name} (${conversationId})` : conversationId
  const thread = scope?.thread_id ? `, thread:${scope.thread_id}` : ''
  return `${displayName}${thread}`
}
