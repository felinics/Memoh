import {
  Avatar,
  Button,
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  Input,
  SearchableSelect,
  Select,
  type SearchableSelectOption,
} from '@memohai/ui'
import { useId, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  useAclChannelIdentityConversationsQuery,
  useAclChannelTypeConversationsQuery,
  useCreateAclRuleMutation,
  useUpdateAclRuleMutation,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { formatRelativeTime } from '@/shared/format'
import { ChannelIcon } from '@/shared/icons'
import { TargetLink } from '@/shared/targets'
import {
  formatPlatformName,
  type AclConversationCandidateLike,
  type AclRuleLike,
  type AclSourceScopeLike,
  type ChannelIdentityLike,
  type ChannelMetaLike,
} from './acl-helpers'

interface RuleFormState {
  readonly effect: 'allow' | 'deny'
  readonly subjectChannelType: string
  readonly channelIdentityId: string
  readonly sourceConversationType: string
  readonly sourceConversationId: string
  readonly sourceThreadId: string
  readonly description: string
}

function createInitialRuleForm(defaultEffect: 'allow' | 'deny', rule: AclRuleLike | null): RuleFormState {
  return {
    effect: rule ? (rule.effect === 'allow' ? 'allow' : 'deny') : defaultEffect,
    subjectChannelType: rule?.subject_channel_type ?? '',
    channelIdentityId: rule?.channel_identity_id ?? '',
    sourceConversationType: rule?.source_scope?.conversation_type ?? '',
    sourceConversationId: rule?.source_scope?.conversation_id ?? '',
    sourceThreadId: rule?.source_scope?.thread_id ?? '',
    description: rule?.description ?? '',
  }
}

function conversationCandidateKey(item: AclConversationCandidateLike): string {
  const channel = item.channel?.trim() ?? ''
  const conversationId = item.conversation_id?.trim() ?? ''
  const threadId = item.thread_id?.trim() ?? ''
  return `${channel}::${conversationId}::${threadId}`
}

export interface RuleEditorProps {
  readonly botId: string
  readonly teamId?: string
  readonly defaultRuleEffect: 'allow' | 'deny'
  readonly platformOptions: readonly SearchableSelectOption<string>[]
  readonly identityCandidates: readonly ChannelIdentityLike[]
  readonly excludedChannelTypes: ReadonlySet<string>
  readonly platformMetaByType: ReadonlyMap<string, ChannelMetaLike>
}

interface AdvancedRulesDialogProps extends RuleEditorProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly editingRule: AclRuleLike | null
}

export function AdvancedRulesDialog({ open, onOpenChange, ...props }: AdvancedRulesDialogProps) {
  const m = useMessages()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="md" showClose>
        <DialogHeader>
          <DialogTitle>
            {props.editingRule ? m.bots_access_editRule() : m.bots_access_addRule()}
          </DialogTitle>
        </DialogHeader>
        <RuleForm key={props.editingRule?.id} {...props} onSaved={() => onOpenChange(false)} />
      </DialogContent>
    </Dialog>
  )
}

interface RuleFormProps extends RuleEditorProps {
  readonly editingRule: AclRuleLike | null
  readonly onSaved: () => void
}

function RuleForm({
  botId,
  teamId,
  defaultRuleEffect,
  editingRule,
  platformOptions,
  identityCandidates,
  excludedChannelTypes,
  platformMetaByType,
  onSaved,
}: RuleFormProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const id = useId()
  const createRule = useCreateAclRuleMutation()
  const updateRule = useUpdateAclRuleMutation()
  const [ruleForm, setRuleForm] = useState(() => createInitialRuleForm(defaultRuleEffect, editingRule))
  const [formErrorMessage, setFormErrorMessage] = useState('')
  const [formErrorDetails, setFormErrorDetails] = useState<unknown>(null)

  const selectedIdentity = identityCandidates.find(
    (item) => item.id && item.id === ruleForm.channelIdentityId,
  )
  const effectivePlatform =
    ruleForm.subjectChannelType.trim() || selectedIdentity?.channel?.trim() || ''

  const showConversationSection =
    ruleForm.sourceConversationType !== '' ||
    Boolean(ruleForm.sourceConversationId) ||
    Boolean(ruleForm.sourceThreadId)

  const identityConversationsQuery = useAclChannelIdentityConversationsQuery(
    botId,
    ruleForm.channelIdentityId,
    {
      teamId,
      enabled: showConversationSection && Boolean(ruleForm.channelIdentityId),
    },
  )

  const platformConversationsQuery = useAclChannelTypeConversationsQuery(
    botId,
    effectivePlatform,
    {
      teamId,
      enabled:
        showConversationSection &&
        !ruleForm.channelIdentityId &&
        Boolean(effectivePlatform),
    },
  )

  const rawObservedConversations: readonly AclConversationCandidateLike[] = ruleForm.channelIdentityId
    ? (identityConversationsQuery.data?.items ?? [])
    : effectivePlatform
      ? (platformConversationsQuery.data?.items ?? [])
      : []

  const observedConversations = rawObservedConversations.filter((item) => {
    if (!item.conversation_id) return false
    const channel = item.channel?.trim() || effectivePlatform
    if (channel && excludedChannelTypes.has(channel)) return false
    if (
      ruleForm.sourceConversationType &&
      item.conversation_type &&
      item.conversation_type !== ruleForm.sourceConversationType
    ) {
      return false
    }
    return true
  })

  const observedConversationMap = new Map<string, AclConversationCandidateLike>()
  const observedConversationOptions: SearchableSelectOption<string>[] = []
  for (const item of observedConversations) {
    const key = conversationCandidateKey(item)
    if (observedConversationMap.has(key)) continue
    observedConversationMap.set(key, item)
    const channel = item.channel?.trim() || effectivePlatform
    const label = item.conversation_name?.trim() || item.conversation_id || key
    const parts: string[] = []
    if (channel) parts.push(formatPlatformName(channel, platformMetaByType, undefined, m))
    if (item.conversation_id && item.conversation_name?.trim()) {
      parts.push(item.conversation_id)
    }
    if (item.thread_id) {
      parts.push(`thread:${item.thread_id}`)
    }
    if (item.last_observed_at) {
      parts.push(`${m.bots_access_lastObserved()} ${formatRelativeTime(item.last_observed_at, { locale })}`)
    }
    observedConversationOptions.push({
      value: key,
      label,
      description: parts.join(', ') || undefined,
      icon: channel ? <ChannelIcon channel={channel} size={14} /> : undefined,
      keywords: [
        item.conversation_name ?? '',
        item.conversation_id ?? '',
        item.thread_id ?? '',
        channel,
      ],
    })
  }

  const matchedConversation = observedConversations.find(
    (item) =>
      (item.conversation_id ?? '') === ruleForm.sourceConversationId &&
      (item.thread_id ?? '') === ruleForm.sourceThreadId,
  )

  const identityOptions: SearchableSelectOption<string>[] = identityCandidates
    .filter((item) => Boolean(item.id) && !excludedChannelTypes.has(item.channel ?? ''))
    .filter((item) => {
      const platform = ruleForm.subjectChannelType.trim()
      if (!platform) return true
      return item.channel === platform
    })
    .map((item) => {
      const label = item.display_name || item.channel_subject_id || item.id || ''
      const channelLabel = item.channel
        ? formatPlatformName(item.channel, platformMetaByType, undefined, m)
        : undefined
      return {
        value: item.id ?? '',
        label,
        description: channelLabel,
        icon: <Avatar size="xs" src={item.avatar_url} name={label} />,
        keywords: [item.display_name ?? '', item.channel_subject_id ?? '', item.channel ?? ''],
      }
    })

  function handlePlatformChange(nextPlatform: string) {
    setRuleForm((prev) => {
      const currentIdentity = identityCandidates.find((item) => item.id === prev.channelIdentityId)
      const clearIdentity =
        Boolean(nextPlatform) &&
        Boolean(currentIdentity?.channel) &&
        currentIdentity?.channel !== nextPlatform
      return {
        ...prev,
        subjectChannelType: nextPlatform,
        channelIdentityId: clearIdentity ? '' : prev.channelIdentityId,
      }
    })
  }

  function handleChatScopeChange(nextScope: string) {
    setRuleForm((prev) => {
      const resetIds = nextScope === '' || nextScope !== prev.sourceConversationType
      return {
        ...prev,
        sourceConversationType: nextScope,
        sourceConversationId: resetIds ? '' : prev.sourceConversationId,
        sourceThreadId: resetIds ? '' : prev.sourceThreadId,
      }
    })
  }

  function handlePickObservedConversation(key: string) {
    const picked = observedConversationMap.get(key)
    if (!picked) return
    setRuleForm((prev) => ({
      ...prev,
      subjectChannelType: prev.subjectChannelType || picked.channel?.trim() || '',
      sourceConversationType: prev.sourceConversationType || picked.conversation_type?.trim() || '',
      sourceConversationId: picked.conversation_id?.trim() ?? '',
      sourceThreadId: picked.thread_id?.trim() ?? '',
    }))
  }

  function buildSourceScope(): AclSourceScopeLike | undefined {
    const conversationType = ruleForm.sourceConversationType.trim()
    const conversationId = ruleForm.sourceConversationId.trim()
    const threadId = ruleForm.sourceThreadId.trim()
    if (!conversationType && !conversationId && !threadId) return undefined
    return {
      ...(conversationType ? { conversation_type: conversationType } : {}),
      ...(conversationId ? { conversation_id: conversationId } : {}),
      ...(threadId ? { thread_id: threadId } : {}),
    }
  }

  async function handleSaveRule(event: FormEvent) {
    event.preventDefault()
    setFormErrorMessage('')
    setFormErrorDetails(null)

    const body = {
      enabled: editingRule?.enabled ?? true,
      effect: ruleForm.effect,
      channel_identity_id: ruleForm.channelIdentityId.trim() || undefined,
      subject_channel_type: ruleForm.subjectChannelType.trim() || undefined,
      source_scope: buildSourceScope(),
      description: ruleForm.description.trim() || undefined,
    }

    try {
      if (editingRule?.id) {
        await updateRule.mutateAsync({
          botId,
          teamId,
          ruleId: editingRule.id,
          body,
        })
      } else {
        await createRule.mutateAsync({
          botId,
          teamId,
          body,
        })
      }
      toast.success(m.bots_access_ruleSaved())
      onSaved()
    } catch (error) {
      const view = formatLocalizedApiError(error, m.bots_access_saveFailed())
      setFormErrorMessage(view.message || m.bots_access_saveFailed())
      setFormErrorDetails(error)
    }
  }

  const isSavingRule = createRule.isPending || updateRule.isPending
  const hasConversationSearchScope = Boolean(ruleForm.channelIdentityId || effectivePlatform)
  const conversationsLoading =
    identityConversationsQuery.isLoading || platformConversationsQuery.isLoading

  return (
    <form
      className="flex min-h-0 flex-col"
      onSubmit={(event) => {
        void handleSaveRule(event)
      }}
    >
      <DialogBody>
        <FormStack>
          <FieldStack label={m.bots_access_effect()} htmlFor={`${id}-effect`}>
            <Select<'allow' | 'deny'>
              id={`${id}-effect`}
              variant="field"
              label={m.bots_access_effect()}
              value={ruleForm.effect}
              onValueChange={(effect) => setRuleForm((prev) => ({ ...prev, effect }))}
              options={[
                { value: 'allow', label: m.bots_access_effectAllow() },
                { value: 'deny', label: m.bots_access_effectDeny() },
              ]}
            />
          </FieldStack>
          <FieldStack label={m.bots_access_platformQuestion()} htmlFor={`${id}-platform`}>
            <SearchableSelect
              id={`${id}-platform`}
              aria-label={m.bots_access_platformQuestion()}
              options={platformOptions}
              value={ruleForm.subjectChannelType}
              onValueChange={handlePlatformChange}
              clearable
              onClear={() => handlePlatformChange('')}
              placeholder={m.bots_access_allPlatforms()}
              searchPlaceholder={m.bots_access_searchPlatform()}
              emptyText={
                <span>
                  {m.bots_access_noPlatformCandidates()}{' '}
                  <TargetLink targetKey="bot.channels.list" onBeforeNavigate={onSaved}>
                    {m.targets_actions_connectChannel()}
                  </TargetLink>
                </span>
              }
              showGroupHeaders={false}
            />
          </FieldStack>
          <FieldStack label={m.bots_access_userQuestion()} htmlFor={`${id}-user`}>
            <SearchableSelect
              id={`${id}-user`}
              aria-label={m.bots_access_userQuestion()}
              options={identityOptions}
              value={ruleForm.channelIdentityId}
              onValueChange={(channelIdentityId) =>
                setRuleForm((prev) => ({ ...prev, channelIdentityId }))
              }
              clearable
              onClear={() => setRuleForm((prev) => ({ ...prev, channelIdentityId: '' }))}
              placeholder={m.bots_access_allUsers()}
              searchPlaceholder={m.bots_access_searchIdentity()}
              emptyText={m.bots_access_noIdentityCandidates()}
              showGroupHeaders={false}
            />
          </FieldStack>
          <FieldStack label={m.bots_access_scopeQuestion()} htmlFor={`${id}-scope`}>
            <Select
              id={`${id}-scope`}
              variant="field"
              label={m.bots_access_scopeQuestion()}
              value={ruleForm.sourceConversationType}
              onValueChange={handleChatScopeChange}
              options={[
                { value: '', label: m.bots_access_chatScopeAny() },
                { value: 'private', label: m.bots_access_privateConversationGroup() },
                { value: 'group', label: m.bots_access_groupConversationGroup() },
                { value: 'thread', label: m.bots_access_threadConversationGroup() },
              ]}
            />
          </FieldStack>

          {showConversationSection && (
            <>
              <FieldStack
                label={m.bots_access_existingConversation()}
                htmlFor={`${id}-chat`}
                help={
                  !hasConversationSearchScope
                    ? m.bots_access_pickTargetForConversationSearch()
                    : !conversationsLoading && observedConversationOptions.length === 0
                      ? m.bots_access_noObservedConversations()
                      : undefined
                }
              >
                <SearchableSelect
                  id={`${id}-chat`}
                  aria-label={m.bots_access_existingConversation()}
                  options={observedConversationOptions}
                  value={matchedConversation ? conversationCandidateKey(matchedConversation) : ''}
                  onValueChange={handlePickObservedConversation}
                  clearable
                  onClear={() =>
                    setRuleForm((prev) => ({
                      ...prev,
                      sourceConversationId: '',
                      sourceThreadId: '',
                    }))
                  }
                  disabled={!hasConversationSearchScope}
                  placeholder={conversationsLoading ? m.common_loading() : m.bots_access_selectConversationSource()}
                  searchPlaceholder={m.bots_access_searchConversationSource()}
                  emptyText={m.bots_access_noObservedConversations()}
                  showGroupHeaders={false}
                />
              </FieldStack>
              <FieldStack label={m.bots_access_conversationId()} htmlFor={`${id}-conversation-id`}>
                <Input
                  id={`${id}-conversation-id`}
                  value={ruleForm.sourceConversationId}
                  onValueChange={(value) =>
                    setRuleForm((prev) => ({ ...prev, sourceConversationId: value }))
                  }
                  placeholder={m.bots_access_conversationIdPlaceholder()}
                />
              </FieldStack>
              {(ruleForm.sourceConversationType === 'thread' || Boolean(ruleForm.sourceThreadId)) && (
                <FieldStack label={m.bots_access_threadId()} htmlFor={`${id}-thread-id`}>
                  <Input
                    id={`${id}-thread-id`}
                    value={ruleForm.sourceThreadId}
                    onValueChange={(value) =>
                      setRuleForm((prev) => ({ ...prev, sourceThreadId: value }))
                    }
                    placeholder={m.bots_access_threadIdPlaceholder()}
                  />
                </FieldStack>
              )}
            </>
          )}

          <FieldStack label={m.bots_access_description()} htmlFor={`${id}-description`}>
            <Input
              id={`${id}-description`}
              value={ruleForm.description}
              onValueChange={(value) => setRuleForm((prev) => ({ ...prev, description: value }))}
              placeholder={m.bots_access_descriptionPlaceholder()}
            />
          </FieldStack>

          {formErrorMessage && (
            <div role="alert" className="space-y-1 text-[12.5px] text-danger">
              <p>{formErrorMessage}</p>
              <ErrorCorrelation error={formErrorDetails} compact />
            </div>
          )}
        </FormStack>
      </DialogBody>

      <DialogFooter>
        <DialogClose
          render={
            <Button type="button" variant="ghost" size="sm" disabled={isSavingRule}>
              {m.common_cancel()}
            </Button>
          }
        />
        <Button type="submit" variant="primary" size="sm" loading={isSavingRule}>
          {editingRule ? m.common_save() : m.bots_access_saveAndEnable()}
        </Button>
      </DialogFooter>
    </form>
  )
}
