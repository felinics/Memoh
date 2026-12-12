<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useQuery } from '@pinia/colada'
import { ActionCard, Badge } from '@felinic/ui'
import { Monitor, Pencil } from 'lucide-vue-next'
import { getBotsByBotIdSettings, type ProjectsAssignment } from '@memohai/sdk'
import { useBotAgentsQuery } from '@/composables/api/useBotAgents'
import { botLabel, type Computer } from './plan'

const props = defineProps<{ task: ProjectsAssignment, computer?: Computer }>()
const { t } = useI18n()
const id = computed(() => props.computer?.id ?? '')
const external = computed(() => !!props.task.bot_agent_id)
const settings = useQuery({
  key: () => ['bot-settings', id.value],
  query: async ({ signal }) => (await getBotsByBotIdSettings({ path: { bot_id: id.value }, signal, throwOnError: true })).data,
  enabled: () => !!id.value && !external.value,
})
const agents = useBotAgentsQuery(computed(() => external.value ? id.value : ''))
const agent = computed(() => agents.data.value?.items?.find(a => a.id === props.task.bot_agent_id && a.enabled))
const issue = computed(() => {
  if (!id.value) return 'pickComputer'
  const query = external.value ? agents : settings
  if (query.isPending.value) return 'checking'
  if (query.error.value) return 'checkFailed'
  if (external.value) return agent.value ? '' : 'agentMissing'
  return settings.data.value?.chat_model_id ? '' : 'missingModel'
})
defineExpose({ issue })
</script>

<template>
  <ActionCard
    type="button"
    :title="task.title"
    :description="[computer && botLabel(computer), agent?.name || t('projects.native'), task.filename].filter(Boolean).join(' · ')"
  >
    <template #icon>
      <Monitor class="text-accent-purple" />
    </template>
    <template #trailing>
      <Badge
        v-if="issue"
        :variant="issue === 'checking' ? 'secondary' : 'warning'"
      >
        {{ t(`projects.${issue}`) }}
      </Badge>
      <Pencil
        class="size-3.5 shrink-0 text-muted-foreground"
        aria-hidden="true"
      />
    </template>
  </ActionCard>
</template>
