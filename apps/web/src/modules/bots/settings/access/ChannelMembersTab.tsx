import {
  Avatar,
  Button,
  CalloutBanner,
  Checkbox,
  ConfirmPopover,
  IconButton,
  InlineLoadingRow,
  Popover,
  PopoverContent,
  PopoverTrigger,
  SearchableSelect,
  SegmentedControl,
  SegmentedItem,
  SettingsRow,
  SettingsSection,
  TargetScope,
  cn,
  useTargetPendingBarrier,
  type SearchableSelectOption,
} from '@memohai/ui'
import { Info, RotateCcw, Trash2 } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  useAclChannelIdentitiesQuery,
  useAclChannelTypeConversationsQuery,
  useAclDefaultEffectQuery,
  useAclRulesQuery,
  useAddChannelManagerMutation,
  useBotChannelsQuery,
  useChannelManagersQuery,
  useChannelsCatalogQuery,
  useCreateAclRuleMutation,
  useDeleteAclRuleMutation,
  useRemoveChannelManagerMutation,
  useUpdateAclDefaultEffectMutation,
  useUpdateAclRuleMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { ChannelIcon } from '@/shared/icons'
import { TargetLink } from '@/shared/targets'
import { AdvancedRulesSection } from './AdvancedRulesSection'
import {
  aggregateMemberRows,
  buildExcludedChannelTypes,
  buildModeDescription,
  computeEffectiveSummary,
  formatPlatformName,
  groupRowKey,
  isPureGroupRule,
  isPureIdentityRule,
  type AclConversationCandidateLike,
  type AclRuleLike,
  type ChannelIdentityLike,
  type ChannelManagerLike,
  type ChannelMetaLike,
  type MemberLocalOverride,
  type MemberRow,
} from './acl-helpers'

interface GroupCandidateMeta {
  readonly channelType: string
  readonly conversationId: string
  readonly label: string
  readonly avatarUrl: string
}

/**
 * Queries observed conversations for up to 12 configured IM platforms using a
 * fixed hook count so Rules of Hooks and React 19 Compiler remain satisfied
 * without needing state synchronization effects.
 */
function useConfiguredPlatformGroupCandidates(
  botId: string,
  platforms: readonly string[],
  teamId?: string,
): AclConversationCandidateLike[] {
  const p0 = platforms[0] ?? ''
  const p1 = platforms[1] ?? ''
  const p2 = platforms[2] ?? ''
  const p3 = platforms[3] ?? ''
  const p4 = platforms[4] ?? ''
  const p5 = platforms[5] ?? ''
  const p6 = platforms[6] ?? ''
  const p7 = platforms[7] ?? ''
  const p8 = platforms[8] ?? ''
  const p9 = platforms[9] ?? ''
  const p10 = platforms[10] ?? ''
  const p11 = platforms[11] ?? ''

  const q0 = useAclChannelTypeConversationsQuery(botId, p0, { teamId, enabled: Boolean(p0) })
  const q1 = useAclChannelTypeConversationsQuery(botId, p1, { teamId, enabled: Boolean(p1) })
  const q2 = useAclChannelTypeConversationsQuery(botId, p2, { teamId, enabled: Boolean(p2) })
  const q3 = useAclChannelTypeConversationsQuery(botId, p3, { teamId, enabled: Boolean(p3) })
  const q4 = useAclChannelTypeConversationsQuery(botId, p4, { teamId, enabled: Boolean(p4) })
  const q5 = useAclChannelTypeConversationsQuery(botId, p5, { teamId, enabled: Boolean(p5) })
  const q6 = useAclChannelTypeConversationsQuery(botId, p6, { teamId, enabled: Boolean(p6) })
  const q7 = useAclChannelTypeConversationsQuery(botId, p7, { teamId, enabled: Boolean(p7) })
  const q8 = useAclChannelTypeConversationsQuery(botId, p8, { teamId, enabled: Boolean(p8) })
  const q9 = useAclChannelTypeConversationsQuery(botId, p9, { teamId, enabled: Boolean(p9) })
  const q10 = useAclChannelTypeConversationsQuery(botId, p10, { teamId, enabled: Boolean(p10) })
  const q11 = useAclChannelTypeConversationsQuery(botId, p11, { teamId, enabled: Boolean(p11) })

  const slots: ReadonlyArray<readonly [string, readonly AclConversationCandidateLike[] | undefined]> = [
    [p0, q0.data?.items],
    [p1, q1.data?.items],
    [p2, q2.data?.items],
    [p3, q3.data?.items],
    [p4, q4.data?.items],
    [p5, q5.data?.items],
    [p6, q6.data?.items],
    [p7, q7.data?.items],
    [p8, q8.data?.items],
    [p9, q9.data?.items],
    [p10, q10.data?.items],
    [p11, q11.data?.items],
  ]

  const seen = new Set<string>()
  const merged: AclConversationCandidateLike[] = []
  for (const [channelType, items] of slots) {
    if (!channelType || !items) continue
    for (const item of items) {
      const channel = item.channel?.trim() || channelType
      const conversationId = item.conversation_id?.trim() ?? ''
      if (!conversationId || !channel || item.conversation_type !== 'group') continue
      const dedupeKey = `${channel}:${conversationId}`
      if (seen.has(dedupeKey)) continue
      seen.add(dedupeKey)
      merged.push({ ...item, channel })
    }
  }
  return merged
}

export interface ChannelMembersTabProps {
  readonly botId: string
  readonly teamId?: string
}

export function ChannelMembersTab({ botId, teamId }: ChannelMembersTabProps) {
  const m = useMessages()
  const defaultEffectQuery = useAclDefaultEffectQuery(botId, { teamId })
  const rulesQuery = useAclRulesQuery(botId, { teamId })
  const managersQuery = useChannelManagersQuery(botId, { teamId })
  const channelCatalogQuery = useChannelsCatalogQuery({ teamId })
  const botChannelsQuery = useBotChannelsQuery(botId, { teamId })
  const identitiesQuery = useAclChannelIdentitiesQuery(botId, { limit: 100 }, { teamId })

  const updateDefaultEffect = useUpdateAclDefaultEffectMutation()
  const createAclRule = useCreateAclRuleMutation()
  const updateAclRule = useUpdateAclRuleMutation()
  const deleteAclRule = useDeleteAclRuleMutation()
  const addChannelManager = useAddChannelManagerMutation()
  const removeChannelManager = useRemoveChannelManagerMutation()

  const [pendingDefaultEffect, setPendingDefaultEffect] = useState<string | null>(null)
  const [pendingIds, setPendingIds] = useState<ReadonlySet<string>>(() => new Set())
  const [busyCounts, setBusyCounts] = useState<ReadonlyMap<string, number>>(() => new Map())
  const [pendingGroupRows, setPendingGroupRows] = useState<ReadonlyMap<string, MemberRow>>(
    () => new Map(),
  )
  const [localOverrides, setLocalOverrides] = useState<ReadonlyMap<string, MemberLocalOverride>>(
    () => new Map(),
  )

  const channelMetas: readonly ChannelMetaLike[] = channelCatalogQuery.data ?? []
  const excludedChannelTypes = buildExcludedChannelTypes(channelMetas)
  const platformMetaByType = new Map<string, ChannelMetaLike>()
  for (const meta of channelMetas) {
    const type = meta.type?.trim()
    if (type) platformMetaByType.set(type, meta)
  }

  const rules: readonly AclRuleLike[] = rulesQuery.data?.items ?? []
  const managers: readonly ChannelManagerLike[] = managersQuery.data?.items ?? []
  const identityCandidates: readonly ChannelIdentityLike[] = identitiesQuery.data?.items ?? []

  // Collect configured + observed platforms for group candidate prefetching
  const configuredPlatformSet = new Set<string>()
  for (const channel of botChannelsQuery.data?.items ?? []) {
    const type = String(channel.channel_type ?? '').trim()
    if (type && !excludedChannelTypes.has(type)) {
      configuredPlatformSet.add(type)
    }
  }
  for (const rule of rules) {
    const type = (rule.subject_channel_type || rule.channel_type || '').trim()
    if (type && !excludedChannelTypes.has(type)) {
      configuredPlatformSet.add(type)
    }
  }
  for (const identity of identityCandidates) {
    const type = identity.channel?.trim() ?? ''
    if (type && !excludedChannelTypes.has(type)) {
      configuredPlatformSet.add(type)
    }
  }
  const configuredPlatforms = [...configuredPlatformSet].sort()

  const groupCandidates = useConfiguredPlatformGroupCandidates(
    botId,
    configuredPlatforms,
    teamId,
  )

  const isInitialLoading =
    (defaultEffectQuery.isPending && defaultEffectQuery.data === undefined) ||
    (rulesQuery.isPending && rulesQuery.data === undefined) ||
    (managersQuery.isPending && managersQuery.data === undefined)

  useTargetPendingBarrier(isInitialLoading, 'bot.access')

  const accessLoadError =
    (defaultEffectQuery.data === undefined ? defaultEffectQuery.error : null) ??
    (rulesQuery.data === undefined ? rulesQuery.error : null) ??
    (managersQuery.data === undefined ? managersQuery.error : null)

  const isAccessReady =
    defaultEffectQuery.data !== undefined &&
    rulesQuery.data !== undefined &&
    managersQuery.data !== undefined

  function retryAccessLoad() {
    void defaultEffectQuery.refetch()
    void rulesQuery.refetch()
    void managersQuery.refetch()
  }

  if (isInitialLoading) {
    return (
      <SettingsSection>
        <InlineLoadingRow size="md" surface="card-row">
          {m.common_loading()}
        </InlineLoadingRow>
      </SettingsSection>
    )
  }

  if (accessLoadError) {
    const errorView = formatLocalizedApiError(accessLoadError, m.common_loadFailed(), { m })
    return (
      <CalloutBanner
        tone="danger"
        title={m.common_loadFailed()}
        description={errorView.message}
        details={<ErrorCorrelation error={accessLoadError} compact />}
        action={
          <Button variant="secondary" size="xs" onClick={retryAccessLoad}>
            {m.common_retry()}
          </Button>
        }
      />
    )
  }

  const serverDefaultEffect = defaultEffectQuery.data?.default_effect ?? 'allow'
  const activeDefaultEffect = pendingDefaultEffect ?? serverDefaultEffect
  const isBlacklistMode = activeDefaultEffect === 'allow'
  const listEntryEffect = isBlacklistMode ? 'deny' : 'allow'

  const identityChatRules = rules.filter(
    (rule) => rule.effect === listEntryEffect && isPureIdentityRule(rule),
  )
  const groupRules = rules.filter(
    (rule) => rule.effect === listEntryEffect && isPureGroupRule(rule),
  )
  const advancedRules = rules.filter(
    (rule) => !(rule.effect === listEntryEffect && (isPureIdentityRule(rule) || isPureGroupRule(rule))),
  )
  const activeModeAdvancedRulesCount = advancedRules.filter(
    (rule) => rule.effect === listEntryEffect,
  ).length

  const modeDescription = buildModeDescription(isBlacklistMode, channelMetas, platformMetaByType, m)
  const effectiveSummary = computeEffectiveSummary(rules, activeDefaultEffect, m)

  const members = aggregateMemberRows({
    isBlacklistMode,
    managers,
    identityChatRules,
    groupRules,
    identityCandidates,
    groupCandidates,
    pendingIds,
    pendingGroupRows,
    localOverrides,
  })

  const platformOptions: SearchableSelectOption<string>[] = [...platformMetaByType.values()]
    .map((meta) => {
      const value = meta.type?.trim() ?? ''
      return {
        value,
        label: formatPlatformName(meta.type, platformMetaByType, meta.display_name, m),
        icon: value ? <ChannelIcon channel={value} size={14} /> : undefined,
      }
    })
    .filter((option) => Boolean(option.value) && !excludedChannelTypes.has(option.value))
    .sort((a, b) => a.label.localeCompare(b.label))

  const presentKeys = new Set(members.map((member) => member.channelIdentityId))
  const groupMetaByKey = new Map<string, GroupCandidateMeta>()

  const identityCandidateOptions: SearchableSelectOption<string>[] = identityCandidates
    .filter(
      (item) =>
        Boolean(item.id) &&
        !presentKeys.has(item.id!) &&
        !excludedChannelTypes.has(item.channel ?? ''),
    )
    .map((item) => {
      const label = item.display_name || item.channel_subject_id || item.id || ''
      const channelLabel = item.channel
        ? formatPlatformName(item.channel, platformMetaByType, undefined, m)
        : undefined
      return {
        value: item.id!,
        label,
        description: channelLabel,
        icon: <Avatar size="xs" src={item.avatar_url} name={label} />,
        group: 'identities',
        groupLabel: m.bots_access_members_identityGroupLabel(),
        keywords: [item.display_name ?? '', item.channel_subject_id ?? '', item.channel ?? ''],
      }
    })

  const groupCandidateOptions: SearchableSelectOption<string>[] = []
  for (const candidate of groupCandidates) {
    const channelType = candidate.channel?.trim() ?? ''
    const conversationId = candidate.conversation_id?.trim() ?? ''
    if (!channelType || !conversationId || excludedChannelTypes.has(channelType)) continue
    const key = groupRowKey(channelType, conversationId)
    if (presentKeys.has(key)) continue
    const label = candidate.conversation_name?.trim() || conversationId
    groupMetaByKey.set(key, {
      channelType,
      conversationId,
      label,
      avatarUrl: candidate.conversation_avatar_url ?? '',
    })
    groupCandidateOptions.push({
      value: key,
      label,
      description: formatPlatformName(channelType, platformMetaByType, undefined, m),
      icon: <Avatar size="xs" src={candidate.conversation_avatar_url} name={label} />,
      group: 'groups',
      groupLabel: m.bots_access_groupConversationGroup(),
      keywords: [candidate.conversation_name ?? '', conversationId, channelType],
    })
  }

  const memberCandidateOptions: SearchableSelectOption<string>[] = [
    ...identityCandidateOptions,
    ...groupCandidateOptions,
  ]

  const memberAddLabel = isBlacklistMode
    ? m.bots_access_members_addBlocked()
    : m.bots_access_members_add()
  const memberEmptyDescription =
    activeModeAdvancedRulesCount > 0
      ? m.bots_access_members_emptyWithRules({ count: activeModeAdvancedRulesCount })
      : isBlacklistMode
        ? m.bots_access_members_emptyBlacklist()
        : m.bots_access_members_emptyWhitelist()

  function addBusy(key: string) {
    setBusyCounts((prev) => {
      const next = new Map(prev)
      next.set(key, (prev.get(key) ?? 0) + 1)
      return next
    })
  }

  function removeBusy(key: string) {
    setBusyCounts((prev) => {
      const next = new Map(prev)
      const count = (prev.get(key) ?? 1) - 1
      if (count <= 0) {
        next.delete(key)
      } else {
        next.set(key, count)
      }
      return next
    })
  }

  function setLocalOverride(key: string, patch: MemberLocalOverride) {
    setLocalOverrides((prev) => {
      const next = new Map(prev)
      next.set(key, { ...prev.get(key), ...patch })
      return next
    })
  }

  function clearLocalOverride(key: string, field?: 'chat' | 'manage') {
    setLocalOverrides((prev) => {
      const next = new Map(prev)
      if (!field) {
        next.delete(key)
      } else {
        const current = next.get(key)
        if (current) {
          const updated: { chat?: boolean; manage?: boolean } = { ...current }
          delete updated[field]
          if (updated.chat === undefined && updated.manage === undefined) {
            next.delete(key)
          } else {
            next.set(key, updated)
          }
        }
      }
      return next
    })
  }

  async function handleSetDefaultEffect(nextEffect: string) {
    if (!isAccessReady || nextEffect === activeDefaultEffect || updateDefaultEffect.isPending) {
      return
    }
    setPendingDefaultEffect(nextEffect)
    setLocalOverrides(new Map())
    try {
      await updateDefaultEffect.mutateAsync({
        botId,
        teamId,
        body: { default_effect: nextEffect },
      })
    } catch (error) {
      toastApiError(error, m.bots_access_saveFailed())
    } finally {
      setPendingDefaultEffect(null)
    }
  }

  async function handleAddMember(rawValue: string) {
    if (!isAccessReady) return
    const value = rawValue.trim()
    if (!value) return

    const isGroup = value.startsWith('group:')
    const groupMeta = isGroup ? groupMetaByKey.get(value) : undefined
    addBusy(value)

    if (isGroup && groupMeta) {
      const nextGroupRow: MemberRow = {
        channelIdentityId: value,
        kind: 'group',
        label: groupMeta.label,
        avatarUrl: groupMeta.avatarUrl,
        channelType: groupMeta.channelType,
        conversationId: groupMeta.conversationId,
        chat: !isBlacklistMode,
        chatRuleIds: [],
        manage: false,
        manageInherited: false,
        manageHasOverride: false,
        bound: false,
      }
      setPendingGroupRows((prev) => new Map(prev).set(value, nextGroupRow))
    } else if (!isGroup) {
      setPendingIds((prev) => new Set(prev).add(value))
    }

    try {
      const effect = isBlacklistMode ? 'deny' : 'allow'
      if (isGroup) {
        if (!groupMeta?.conversationId || !groupMeta?.channelType) {
          throw new Error('Missing group conversation metadata')
        }
        await createAclRule.mutateAsync({
          botId,
          teamId,
          body: {
            enabled: true,
            effect,
            subject_channel_type: groupMeta.channelType,
            source_scope: {
              conversation_type: 'group',
              conversation_id: groupMeta.conversationId,
            },
          },
        })
      } else {
        await createAclRule.mutateAsync({
          botId,
          teamId,
          body: {
            enabled: true,
            effect,
            channel_identity_id: value,
          },
        })
      }
      toast.success(
        isBlacklistMode ? m.bots_access_members_blocked() : m.bots_access_members_added(),
      )
    } catch (error) {
      toastApiError(
        error,
        isBlacklistMode ? m.bots_access_members_blockFailed() : m.bots_access_members_addFailed(),
      )
    } finally {
      if (isGroup) {
        setPendingGroupRows((prev) => {
          const next = new Map(prev)
          next.delete(value)
          return next
        })
      } else {
        setPendingIds((prev) => {
          const next = new Set(prev)
          next.delete(value)
          return next
        })
      }
      removeBusy(value)
    }
  }

  async function toggleChat(member: MemberRow, next: boolean) {
    if (!isAccessReady) return
    const key = member.channelIdentityId
    setLocalOverride(key, { chat: next })
    addBusy(key)

    const desiredEnabled = !isBlacklistMode
    const effect = isBlacklistMode ? 'deny' : 'allow'
    const ruleIds = member.chatRuleIds.length > 0
      ? member.chatRuleIds
      : member.chatRuleId
        ? [member.chatRuleId]
        : []

    try {
      if (member.kind === 'group') {
        const conversationId = member.conversationId ?? ''
        const channelType = member.channelType ?? ''
        if (!conversationId || !channelType) {
          throw new Error('Missing group info')
        }
        if (next === desiredEnabled) {
          if (ruleIds.length > 0) {
            await Promise.all(
              ruleIds.map((ruleId) =>
                updateAclRule.mutateAsync({
                  botId,
                  teamId,
                  ruleId,
                  body: {
                    enabled: true,
                    effect,
                    subject_channel_type: channelType,
                    source_scope: { conversation_type: 'group', conversation_id: conversationId },
                  },
                }),
              ),
            )
          } else {
            await createAclRule.mutateAsync({
              botId,
              teamId,
              body: {
                enabled: true,
                effect,
                subject_channel_type: channelType,
                source_scope: { conversation_type: 'group', conversation_id: conversationId },
              },
            })
          }
        } else if (ruleIds.length > 0) {
          await Promise.all(
            ruleIds.map((ruleId) =>
              updateAclRule.mutateAsync({
                botId,
                teamId,
                ruleId,
                body: {
                  enabled: false,
                  effect,
                  subject_channel_type: channelType,
                  source_scope: { conversation_type: 'group', conversation_id: conversationId },
                },
              }),
            ),
          )
        }
      } else if (next === desiredEnabled) {
        if (ruleIds.length > 0) {
          await Promise.all(
            ruleIds.map((ruleId) =>
              updateAclRule.mutateAsync({
                botId,
                teamId,
                ruleId,
                body: {
                  enabled: true,
                  effect,
                  channel_identity_id: member.channelIdentityId,
                },
              }),
            ),
          )
        } else {
          await createAclRule.mutateAsync({
            botId,
            teamId,
            body: {
              enabled: true,
              effect,
              channel_identity_id: member.channelIdentityId,
            },
          })
        }
      } else if (ruleIds.length > 0) {
        await Promise.all(
          ruleIds.map((ruleId) =>
            updateAclRule.mutateAsync({
              botId,
              teamId,
              ruleId,
              body: {
                enabled: false,
                effect,
                channel_identity_id: member.channelIdentityId,
              },
            }),
          ),
        )
      }
    } catch (error) {
      toastApiError(error, m.bots_access_members_updateFailed())
    } finally {
      clearLocalOverride(key, 'chat')
      removeBusy(key)
    }
  }

  async function toggleManage(member: MemberRow, next: boolean) {
    if (!isAccessReady || member.kind === 'group') return
    const key = member.channelIdentityId
    setLocalOverride(key, { manage: next })
    addBusy(key)
    try {
      await addChannelManager.mutateAsync({
        botId,
        teamId,
        body: {
          channel_identity_id: member.channelIdentityId,
          granted: next,
        },
      })
    } catch (error) {
      toastApiError(error, m.bots_access_members_updateFailed())
    } finally {
      clearLocalOverride(key, 'manage')
      removeBusy(key)
    }
  }

  async function recoverInherit(member: MemberRow) {
    const key = member.channelIdentityId
    addBusy(key)
    try {
      await removeChannelManager.mutateAsync({
        botId,
        teamId,
        channelIdentityId: key,
      })
      toast.success(m.bots_access_members_updated())
    } catch (error) {
      toastApiError(error, m.bots_access_members_updateFailed())
    } finally {
      removeBusy(key)
    }
  }

  async function removeMember(member: MemberRow) {
    const key = member.channelIdentityId
    addBusy(key)
    const ruleIds = member.chatRuleIds.length > 0
      ? member.chatRuleIds
      : member.chatRuleId
        ? [member.chatRuleId]
        : []
    try {
      if (ruleIds.length > 0) {
        await Promise.all(
          ruleIds.map((ruleId) => deleteAclRule.mutateAsync({ botId, teamId, ruleId })),
        )
      }
      if (member.manageHasOverride || (member.manage && !member.manageInherited)) {
        await removeChannelManager.mutateAsync({
          botId,
          teamId,
          channelIdentityId: key,
        })
      }
      setPendingIds((prev) => {
        const next = new Set(prev)
        next.delete(key)
        return next
      })
      toast.success(m.bots_access_members_removed())
    } catch (error) {
      toastApiError(error, m.bots_access_members_removeFailed())
    } finally {
      clearLocalOverride(key)
      removeBusy(key)
    }
  }

  return (
    <TargetScope prefix="bot.access">
      <div className="space-y-5 md:space-y-7">
      <SettingsSection target="mode">
        <SettingsRow
          first
          stack="sm"
          label={m.bots_access_modeTitle()}
          description={modeDescription}
        >
          <SegmentedControl label={m.bots_access_modeTitle()}>
            <SegmentedItem
              active={isBlacklistMode}
              disabled={updateDefaultEffect.isPending}
              onClick={() => {
                void handleSetDefaultEffect('allow')
              }}
            >
              {m.bots_access_blacklistMode()}
            </SegmentedItem>
            <SegmentedItem
              active={!isBlacklistMode}
              disabled={updateDefaultEffect.isPending}
              onClick={() => {
                void handleSetDefaultEffect('deny')
              }}
            >
              {m.bots_access_whitelistMode()}
            </SegmentedItem>
          </SegmentedControl>
        </SettingsRow>

        {!rulesQuery.isPending && effectiveSummary && (
          <SettingsRow stack="always">
            <div className="space-y-0.5">
              <p className="text-[12.5px] font-medium text-ink">
                {m.bots_access_effective_title()}
              </p>
              <p className="text-[12.5px] leading-relaxed text-ink-3">{effectiveSummary}</p>
            </div>
          </SettingsRow>
        )}
      </SettingsSection>

      <SettingsSection
        title={m.bots_access_members_title()}
        target="members"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
        description={members.length ? m.bots_access_members_subtitle() : undefined}
      >
        <SettingsRow label={memberAddLabel} stack="sm">
          <SearchableSelect
            variant="quiet"
            popoverWidth="w-[min(320px,calc(100vw-32px))]"
            options={memberCandidateOptions}
            value=""
            onValueChange={(value) => {
              void handleAddMember(value)
            }}
            placeholder={m.bots_access_members_searchIdentity()}
            aria-label={memberAddLabel}
            searchPlaceholder={m.bots_access_members_searchIdentity()}
            emptyText={
              <span>
                {m.bots_access_members_noIdentityCandidates()}{' '}
                <TargetLink targetKey="bot.channels.list">
                  {m.targets_actions_connectChannel()}
                </TargetLink>
              </span>
            }
            showGroupHeaders
          />
        </SettingsRow>
        {members.length === 0 ? (
          <SettingsRow label={memberEmptyDescription} description={m.bots_access_members_subtitle()} />
        ) : (
          members.map((member) => {
            const isBusy = (busyCounts.get(member.channelIdentityId) ?? 0) > 0
            const isGroup = member.kind === 'group'
            return (
              <SettingsRow
                key={member.channelIdentityId}
                summary
                inset="left-[52px]"
              >
                <div className="flex w-full flex-wrap items-center gap-x-2.5 gap-y-2 @[420px]/settings-card:flex-nowrap">
                  <div className="flex min-w-0 flex-1 items-center gap-2.5">
                    <Avatar size="xs" className="size-7" src={member.avatarUrl} name={member.label} />

                    <div className="min-w-0 flex-1">
                      <p className="truncate text-[13.5px] font-medium text-ink">{member.label}</p>
                      {member.channelType && (
                        <div className="mt-0.5 flex items-center gap-1 text-[12px] text-ink-3">
                          <ChannelIcon channel={member.channelType} size={12} />
                          <span className="truncate">
                            {formatPlatformName(member.channelType, platformMetaByType, undefined, m)}
                          </span>
                          {isGroup && (
                            <span className="shrink-0">({m.bots_access_members_groupBadge()})</span>
                          )}
                        </div>
                      )}
                    </div>
                  </div>

                  <div className="flex basis-full items-center gap-3 pl-9 @[420px]/settings-card:order-2 @[420px]/settings-card:basis-auto @[420px]/settings-card:gap-2.5 @[420px]/settings-card:pl-0">
                    <label className="flex cursor-pointer items-center gap-1.5 text-[12px] text-ink select-none max-md:min-h-9 max-md:text-[13px]">
                      <Checkbox
                        checked={member.chat}
                        disabled={isBusy}
                        onCheckedChange={(checked) => {
                          void toggleChat(member, checked)
                        }}
                      />
                      <span>{m.bots_access_members_chat()}</span>
                    </label>

                    <label
                      className={cn(
                        'flex items-center gap-1.5 text-[12px] select-none max-md:min-h-9 max-md:text-[13px]',
                        isGroup ? 'cursor-not-allowed text-ink-3' : 'cursor-pointer text-ink',
                      )}
                    >
                      <Checkbox
                        checked={member.manage}
                        disabled={isBusy || isGroup}
                        onCheckedChange={(checked) => {
                          void toggleManage(member, checked)
                        }}
                      />
                      <span>{m.bots_access_members_manage()}</span>
                    </label>
                  </div>

                  <div className="flex shrink-0 items-center @[420px]/settings-card:order-3">
                    {(member.bound || member.manageInherited) && (
                      <Popover>
                        <PopoverTrigger
                          render={
                            <IconButton
                              label={m.bots_access_members_platformMember()}
                              size="xs"
                              quiet
                              tip={false}
                              className="max-md:size-9"
                            >
                              <Info size={13.5} strokeWidth={1.7} aria-hidden="true" />
                            </IconButton>
                          }
                        />
                        <PopoverContent
                          align="end"
                          className="w-72 max-w-[calc(100vw-24px)] space-y-2.5 p-3.5 text-left"
                        >
                          <div className="flex items-center gap-1.5 text-[12.5px] font-medium text-ink">
                            <Info size={13.5} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />
                            <span>{m.bots_access_members_platformMember()}</span>
                          </div>
                          <p className="text-[12px] leading-relaxed text-ink-2">
                            {member.manageInherited
                              ? member.manageHasOverride
                                ? m.bots_access_members_overrideActive()
                                : m.bots_access_members_inheritedFollowing()
                              : m.bots_access_members_platformMemberHint()}
                          </p>
                          {member.manageInherited && member.manageHasOverride && (
                            <Button
                              variant="secondary"
                              size="xs"
                              className="w-full"
                              disabled={isBusy}
                              leadingIcon={<RotateCcw size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                              onClick={() => {
                                void recoverInherit(member)
                              }}
                            >
                              {m.bots_access_members_recoverInherit()}
                            </Button>
                          )}
                        </PopoverContent>
                      </Popover>
                    )}

                    {!member.bound && !member.manageInherited && (
                      <ConfirmPopover
                        title={
                          isGroup
                            ? m.bots_access_members_removeGroupConfirm()
                            : m.bots_access_members_removeConfirm()
                        }
                        destructive
                        confirmLabel={m.common_delete()}
                        cancelLabel={m.common_cancel()}
                        disabled={isBusy}
                        onConfirm={() => removeMember(member)}
                        trigger={
                          <IconButton
                            label={m.common_delete()}
                            size="xs"
                            quiet
                            tip={false}
                            disabled={isBusy}
                          >
                            <Trash2 size={13.5} strokeWidth={1.7} aria-hidden="true" />
                          </IconButton>
                        }
                      />
                    )}
                  </div>
                </div>
              </SettingsRow>
            )
          })
        )}
      </SettingsSection>

      <AdvancedRulesSection
        botId={botId}
        teamId={teamId}
        defaultRuleEffect={listEntryEffect}
        advancedRules={advancedRules}
        platformOptions={platformOptions}
        identityCandidates={identityCandidates}
        excludedChannelTypes={excludedChannelTypes}
        platformMetaByType={platformMetaByType}
      />
      </div>
    </TargetScope>
  )
}
