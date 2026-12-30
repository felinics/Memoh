import {
  Avatar,
  Badge,
  ConfirmPopover,
  IconButton,
  SearchInput,
  SettingsRow,
  SettingsSection,
  Switch,
} from '@memohai/ui'
import { Plus, SquarePen, Trash2, Users } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { useDeleteAclRuleMutation, useUpdateAclRuleMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ChannelIcon } from '@/shared/icons'
import { AdvancedRulesDialog, type RuleEditorProps } from './AdvancedRulesDialog'
import {
  describeRuleTarget,
  ruleScopeDetail,
  ruleScopePrefix,
  ruleTargetFallback,
  type AclRuleLike,
} from './acl-helpers'

interface AdvancedRulesSectionProps extends RuleEditorProps {
  readonly advancedRules: readonly AclRuleLike[]
}

export function AdvancedRulesSection({ advancedRules, ...props }: AdvancedRulesSectionProps) {
  const { botId, teamId, platformMetaByType } = props
  const m = useMessages()
  const updateRule = useUpdateAclRuleMutation()
  const deleteRule = useDeleteAclRuleMutation()
  const [ruleSearchQuery, setRuleSearchQuery] = useState('')
  const [formVisible, setFormVisible] = useState(false)
  const [editingRule, setEditingRule] = useState<AclRuleLike | null>(null)
  const [busyRuleId, setBusyRuleId] = useState<string | null>(null)

  const normalizedQuery = ruleSearchQuery.trim().toLowerCase()
  const filteredAdvancedRules = normalizedQuery
    ? advancedRules.filter((rule) =>
        [
          describeRuleTarget(rule, platformMetaByType, m),
          ruleScopePrefix(rule, m),
          ruleScopeDetail(rule),
          rule.description ?? '',
        ].some((text) => text.toLowerCase().includes(normalizedQuery)),
      )
    : advancedRules

  function openRuleEditor(rule: AclRuleLike | null) {
    setEditingRule(rule)
    setFormVisible(true)
  }

  async function handleToggleEnabled(rule: AclRuleLike, enabled: boolean) {
    if (!rule.id) return
    setBusyRuleId(rule.id)
    try {
      await updateRule.mutateAsync({
        botId,
        teamId,
        ruleId: rule.id,
        body: {
          enabled,
          effect: rule.effect ?? 'deny',
          channel_identity_id: rule.channel_identity_id,
          subject_channel_type: rule.subject_channel_type,
          source_scope: rule.source_scope,
          description: rule.description,
        },
      })
    } catch (error) {
      toastApiError(error, m.bots_access_saveFailed())
    } finally {
      setBusyRuleId(null)
    }
  }

  async function handleDeleteRule(ruleId: string) {
    setBusyRuleId(ruleId)
    try {
      await deleteRule.mutateAsync({ botId, teamId, ruleId })
      if (advancedRules.length === 1) setRuleSearchQuery('')
      toast.success(m.bots_access_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.bots_access_deleteFailed())
    } finally {
      setBusyRuleId(null)
    }
  }

  return (
    <>
      <SettingsSection title={m.bots_access_advanced_entryTitle()}>
        <SettingsRow
          label={m.bots_access_addRule()}
          leading={<Plus size={16} strokeWidth={1.65} aria-hidden />}
          description={advancedRules.length === 0 ? m.bots_access_rulesEmptyDescription() : undefined}
          onClick={() => openRuleEditor(null)}
        />
        {advancedRules.length > 0 && (
          <SettingsRow>
            <SearchInput
              aria-label={m.bots_access_searchRules()}
              value={ruleSearchQuery}
              onValueChange={setRuleSearchQuery}
              placeholder={m.bots_access_searchRules()}
            />
          </SettingsRow>
        )}
        {advancedRules.length > 0 && filteredAdvancedRules.length === 0 && (
          <SettingsRow>
            <span className="text-[13px] text-ink-2">{m.bots_access_searchNoMatch()}</span>
          </SettingsRow>
        )}
        {filteredAdvancedRules.map((rule) => {
          const targetText = describeRuleTarget(rule, platformMetaByType, m)
          const scopePrefix = ruleScopePrefix(rule, m)
          const scopeDetail = ruleScopeDetail(rule)
          const isBusy = !rule.id || busyRuleId === rule.id
          const isAllow = rule.effect === 'allow'

          return (
            <SettingsRow
              key={rule.id ?? `${targetText}-${scopePrefix}-${scopeDetail}`}
              leading={
                rule.subject_channel_type ? (
                  <ChannelIcon channel={rule.subject_channel_type} size={18} />
                ) : rule.channel_identity_id ? (
                  <Avatar
                    size="xs"
                    src={rule.channel_identity_avatar_url}
                    name={targetText}
                    fallback={ruleTargetFallback(rule, platformMetaByType, m)}
                  />
                ) : (
                  <Users size={18} strokeWidth={1.65} className="text-ink-2" aria-hidden />
                )
              }
              label={
                <span className="flex flex-wrap items-center gap-1.5">
                  <span className="truncate">{targetText}</span>
                  <Badge variant={isAllow ? 'ok' : 'danger'} size="xs">
                    {isAllow ? m.bots_access_effectAllow() : m.bots_access_effectDeny()}
                  </Badge>
                </span>
              }
              description={
                <span className="block truncate">
                  {[scopePrefix, scopeDetail, rule.description].filter(Boolean).join(', ')}
                </span>
              }
            >
              <div className="flex items-center gap-1.5">
                <IconButton
                  label={m.common_edit()}
                  size="xs"
                  quiet
                  disabled={isBusy}
                  onClick={() => openRuleEditor(rule)}
                >
                  <SquarePen size={13.5} strokeWidth={1.7} aria-hidden="true" />
                </IconButton>
                {rule.id && (
                  <ConfirmPopover
                    title={m.bots_access_deleteConfirmDescription()}
                    destructive
                    confirmLabel={m.common_delete()}
                    cancelLabel={m.common_cancel()}
                    disabled={isBusy}
                    onConfirm={() => handleDeleteRule(rule.id!)}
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
                <Switch
                  aria-label={targetText}
                  checked={Boolean(rule.enabled)}
                  disabled={isBusy}
                  onCheckedChange={(checked) => {
                    void handleToggleEnabled(rule, checked)
                  }}
                />
              </div>
            </SettingsRow>
          )
        })}
      </SettingsSection>
      <AdvancedRulesDialog
        {...props}
        open={formVisible}
        editingRule={editingRule}
        onOpenChange={setFormVisible}
      />
    </>
  )
}
