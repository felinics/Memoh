import { Select, SettingsSection } from '@memohai/ui'
import type { useAcpProfilesQuery, useBotAgentsQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { AgentBrandIcon } from './AgentBrandIcon'
import { BotPreferenceRow } from '../BotPreferenceRow'
import { useBotPreferences } from '../use-bot-preferences'
import {
  EXTERNAL_AGENT_DEFAULT_PROJECT_MODE,
  EXTERNAL_AGENT_DEFAULT_PROJECT_PATH,
  getBotAgentDisplayName,
  getBotAgentProvider,
  isDirectAgentRuntime,
  isSelectableBotAgent,
  normalizeBotAgentRuntime,
} from '../model/model-helpers'

const MEMOH_AGENT_VALUE = 'memoh'
const BOT_AGENT_VALUE_PREFIX = 'agent:'

interface DefaultAgentSectionProps {
  readonly botId: string
  readonly teamId?: string
  readonly agentsQuery: ReturnType<typeof useBotAgentsQuery>
  readonly profilesQuery: ReturnType<typeof useAcpProfilesQuery>
}

export function DefaultAgentSection({ botId, teamId, agentsQuery, profilesQuery }: DefaultAgentSectionProps) {
  const m = useMessages()
  const { query, settings, disabled, save } = useBotPreferences(botId, teamId)
  const botAgents = agentsQuery.data?.items ?? []
  const acpProfiles = profilesQuery.data?.items ?? []
  const selectableAgents = botAgents.filter((agent) =>
    isSelectableBotAgent(agent, acpProfiles),
  )
  const defaultBotAgentId = settings?.default_bot_agent_id?.trim() ?? ''
  const selectedAgent = botAgents.find((agent) => agent.id === defaultBotAgentId)
  const defaultAgentValue = defaultBotAgentId
    ? `${BOT_AGENT_VALUE_PREFIX}${defaultBotAgentId}`
    : MEMOH_AGENT_VALUE
  const selectedAgentUnavailable = Boolean(
    defaultBotAgentId &&
      (!selectedAgent || !isSelectableBotAgent(selectedAgent, acpProfiles)),
  )

  const defaultAgentOptions = [
    { value: MEMOH_AGENT_VALUE, label: m.chat_agentMemoh() },
    ...selectableAgents.map((agent) => ({
      value: `${BOT_AGENT_VALUE_PREFIX}${agent.id!}`,
      label: getBotAgentDisplayName(agent),
      icon: <AgentBrandIcon provider={getBotAgentProvider(agent)} size={16} />,
    })),
  ]
  if (selectedAgentUnavailable) {
    defaultAgentOptions.push({
      value: defaultAgentValue,
      label: m.bots_settings_defaultAgentUnavailable(),
    })
  }

  function handleDefaultAgentChange(nextValue: string) {
    if (nextValue === MEMOH_AGENT_VALUE) {
      save({
        default_bot_agent_id: '',
        chat_runtime: 'model',
        chat_acp_agent_id: '',
      })
      return
    }
    if (!nextValue.startsWith(BOT_AGENT_VALUE_PREFIX)) return
    const agentId = nextValue.slice(BOT_AGENT_VALUE_PREFIX.length).trim()
    const agent = selectableAgents.find((item) => item.id === agentId)
    if (!agent?.id) return

    const runtime = normalizeBotAgentRuntime(agent.runtime)
    const direct = isDirectAgentRuntime(runtime)
    save({
      default_bot_agent_id: agent.id.trim(),
      chat_runtime: direct ? runtime : 'acp_agent',
      chat_acp_agent_id: direct ? '' : getBotAgentProvider(agent),
      chat_acp_project_path:
        settings?.chat_acp_project_path || EXTERNAL_AGENT_DEFAULT_PROJECT_PATH,
      chat_acp_project_mode:
        settings?.chat_acp_project_mode || EXTERNAL_AGENT_DEFAULT_PROJECT_MODE,
    })
  }

  return (
    <SettingsSection>
      <BotPreferenceRow label={m.bots_settings_defaultAgent()} sources={[query, agentsQuery, profilesQuery]}>
        {defaultAgentOptions.length === 1 ? (
          <span>{m.chat_agentMemoh()}</span>
        ) : (
          <div className="min-w-0" title={m.bots_settings_defaultAgentDescription()}>
            <Select
              label={m.bots_settings_defaultAgent()}
              value={defaultAgentValue}
              options={defaultAgentOptions}
              disabled={disabled}
              onValueChange={handleDefaultAgentChange}
            />
          </div>
        )}
      </BotPreferenceRow>
      {selectedAgentUnavailable && agentsQuery.isSuccess && profilesQuery.isSuccess && (
        <p role="status" className="px-3.5 pb-3 text-[13px] text-ink-2">
          {m.bots_settings_defaultAgentUnavailableDescription()}
        </p>
      )}
    </SettingsSection>
  )
}
