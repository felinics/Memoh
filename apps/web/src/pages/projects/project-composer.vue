<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { createReusableTemplate } from '@vueuse/core'
import { useCompactShell } from '@/composables/useEnvironment'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { useForm } from 'vee-validate'
import { toTypedSchema } from '@vee-validate/zod'
import { z } from 'zod'
import {
  Button, CalloutBanner, FieldStack, FormControl, FormField, FormStack, Input, PageShell,
  SectionGroup, SegmentedControl, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, Textarea,
} from '@felinic/ui'
import { PanelsTopLeft, Play, Plus, WandSparkles } from 'lucide-vue-next'
import type { BotsBot, ProjectsAssignment, ProjectsProposal } from '@memohai/sdk'
import LoadingButton from '@/components/loading-button/index.vue'
import { useStartProject } from '@/composables/api/useProjects'
import { useProjectDrafts, type ProjectPreset } from '@/store/project-drafts'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { applyProposal, assignComputer, canAssign, freshPlan, MAX_TASKS, readyComputers } from './plan'
import PlanProposal from './plan-proposal.vue'
import ProjectFlow from './project-flow.vue'
import AssignmentCard from './assignment-card.vue'
import AssignmentEditor from './assignment-editor.vue'

const compact = useCompactShell()
const [DefineAssignmentActions, ReuseAssignmentActions] = createReusableTemplate()
const props = defineProps<{ bots: BotsBot[] }>()
const emit = defineEmits<{ created: [id: string], example: [] }>()
const { t } = useI18n()
const router = useRouter()
const drafts = useProjectDrafts()
const presets = computed(() => (['web', 'module', 'patch', 'custom'] as const)
  .map(value => ({ value, label: t(`projects.templates.${value}.label`) })))
const computers = computed(() => readyComputers(props.bots))
function planFor(key: ProjectPreset) {
  drafts.plans[key] ??= freshPlan(key, computers.value, t)
  return drafts.plans[key]!
}
planFor(drafts.preset)
const plan = computed(() => drafts.plans[drafts.preset]!)
const { values, handleSubmit, resetForm, setFieldValue } = useForm({
  validationSchema: computed(() => toTypedSchema(z.object({
    title: z.string().trim().min(1, t('projects.required')).max(100),
    goal: z.string().trim().min(1, t('projects.required')).max(8000),
  }))),
  initialValues: { title: plan.value.title, goal: plan.value.goal },
})
watch(() => [values.title, values.goal] as const, ([title, goal]) => {
  plan.value.title = title ?? ''
  plan.value.goal = goal ?? ''
}, { flush: 'sync' })

const { mutateAsync: start, isLoading, error, reset } = useStartProject()
function selectPreset(key: ProjectPreset) {
  if (key === drafts.preset || isLoading.value) return
  const { title, goal } = planFor(key)
  drafts.preset = key
  resetForm({ values: { title, goal } })
  reset()
}

const cards = ref<InstanceType<typeof AssignmentCard>[]>([])
const planning = ref(false)
function useProposal(proposal: ProjectsProposal) {
  plan.value.tasks = applyProposal(plan.value.tasks, proposal)
  if (!values.title?.trim()) setFieldValue('title', proposal.title)
  planning.value = false
}
const editing = ref<number | null>(null)
const editingTask = computed(() => editing.value !== null ? plan.value.tasks[editing.value] : null)
const others = computed(() => plan.value.tasks.filter((_, index) => index !== editing.value))
const unassigned = computed(() => computers.value.filter(bot => !others.value.some(task => task.bot_id === bot.id)))
const selectable = computed(() => canAssign(plan.value.tasks, computers.value))
const configured = computed(() => cards.value.length === plan.value.tasks.length && cards.value.every(card => !card.issue))
const needsSetup = computed(() => cards.value.some(card => card.issue && card.issue !== 'checking'))

// On return from creating a bot, only fill previously empty slots. Never
// replace a selected computer on a background refresh or a permission change.
watch([computers, plan], () => {
  for (const task of plan.value.tasks) {
    if (!task.bot_id) {
      task.bot_id = computers.value.find(bot => !plan.value.tasks.some(item => item.bot_id === bot.id))?.id ?? ''
    }
  }
}, { immediate: true })

function saveAssignment(task: ProjectsAssignment) {
  if (editing.value === null) return
  assignComputer(plan.value.tasks, editing.value, task)
  editing.value = null
}
function removeAssignment() {
  if (editing.value === null || plan.value.tasks.length <= 2) return
  plan.value.tasks.splice(editing.value, 1)
  editing.value = null
}

let mounted = true
onBeforeUnmount(() => { mounted = false })
const launch = handleSubmit(async ({ title, goal }) => {
  if (isLoading.value || !configured.value || !selectable.value) return
  const key = drafts.preset
  const { request_id, tasks } = plan.value
  try {
    const project = await start({ request_id, title, goal, tasks: tasks.map(task => ({ ...task })) })
    if (!mounted || drafts.plans[key]?.request_id !== request_id) return
    drafts.plans[key] = freshPlan(key, computers.value, t)
    emit('created', project.id)
  } catch {
    // The mutation retains the localized error and the same retry identity.
  }
})
</script>

<template>
  <DefineAssignmentActions>
    <Button
      type="button"
      variant="outline"
      size="sm"
      data-plan-project
      :disabled="!selectable || !values.goal?.trim() || isLoading"
      @click="planning = true"
    >
      <WandSparkles />
      {{ t('projects.plan') }}
    </Button>
    <Button
      v-if="plan.tasks.length < MAX_TASKS && computers.length > plan.tasks.length"
      variant="ghost"
      type="button"
      size="sm"
      :disabled="isLoading"
      @click="editing = plan.tasks.length"
    >
      <Plus />
      {{ t('projects.addTask') }}
    </Button>
    <Button
      v-else-if="computers.length < MAX_TASKS"
      data-add-computer
      type="button"
      variant="ghost"
      size="sm"
      :disabled="isLoading"
      @click="router.push({ name: 'bot-new', query: { from: 'projects' } })"
    >
      <Plus />
      {{ t('projects.addComputer') }}
    </Button>
  </DefineAssignmentActions>
  <PageShell
    width="xl"
    :title="t('projects.title')"
    :description="t('projects.tagline')"
  >
    <template #actions>
      <Select
        v-if="compact"
        :model-value="drafts.preset"
        :disabled="isLoading"
        @update:model-value="key => key && selectPreset(key as ProjectPreset)"
      >
        <SelectTrigger :aria-label="t('projects.template')">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem
            v-for="preset in presets"
            :key="preset.value"
            :value="preset.value"
          >
            {{ preset.label }}
          </SelectItem>
        </SelectContent>
      </Select>
      <SegmentedControl
        v-else
        :model-value="drafts.preset"
        :items="presets"
        :aria-label="t('projects.template')"
        @update:model-value="selectPreset"
      />
    </template>
    <form
      data-project-plan
      class="space-y-8"
      novalidate
      @submit="launch"
    >
      <FormStack>
        <FormField
          v-slot="{ componentField }"
          name="title"
          :validate-on-blur="false"
        >
          <FieldStack :label="t('projects.name')">
            <FormControl>
              <Input
                v-bind="componentField"
                data-project-title
                maxlength="100"
                :disabled="isLoading"
                :placeholder="t('projects.namePlaceholder')"
              />
            </FormControl>
          </FieldStack>
        </FormField>
        <FormField
          v-slot="{ componentField }"
          name="goal"
          :validate-on-blur="false"
        >
          <FieldStack :label="t('projects.goal')">
            <FormControl>
              <Textarea
                v-bind="componentField"
                data-project-goal
                size="lg"
                class="max-h-48"
                maxlength="8000"
                :disabled="isLoading"
                :placeholder="t(drafts.preset === 'patch' ? 'projects.templates.patch.placeholder' : 'projects.goalPlaceholder')"
              />
            </FormControl>
          </FieldStack>
        </FormField>
      </FormStack>

      <SectionGroup
        :title="t('projects.division')"
        :description="t('projects.editHint')"
      >
        <template
          v-if="!compact"
          #actions
        >
          <ReuseAssignmentActions />
        </template>
        <div
          v-if="compact"
          class="flex flex-wrap gap-2"
        >
          <ReuseAssignmentActions />
        </div>
        <ProjectFlow :states="plan.tasks.map(() => 'draft')">
          <AssignmentCard
            v-for="(item, index) in plan.tasks"
            :key="item.filename"
            ref="cards"
            data-assignment
            :task="item"
            :computer="computers.find(bot => bot.id === item.bot_id)"
            :disabled="isLoading"
            @click="editing = index"
          />
        </ProjectFlow>
      </SectionGroup>

      <CalloutBanner
        v-if="computers.length < 2 || !selectable || needsSetup"
        tone="warning"
        :description="computers.length < plan.tasks.length
          ? t('projects.setupCount', { count: computers.length, required: plan.tasks.length })
          : t('projects.setupHint')"
      >
        <Button
          type="button"
          variant="outline"
          size="sm"
          @click="router.push({ name: 'bots' })"
        >
          {{ t('sidebar.bots') }}
        </Button>
      </CalloutBanner>
      <CalloutBanner
        v-if="error"
        tone="destructive"
        :title="resolveApiErrorMessage(error, t('projects.startFailed'))"
        :description="t('projects.startRecovery')"
      />
      <div class="flex flex-wrap items-center justify-between gap-4">
        <p class="max-w-xl text-body leading-relaxed text-muted-foreground">
          {{ computers.length < 2 ? t('projects.freeDemo') : t('projects.cost', { count: plan.tasks.length }) }}
        </p>
        <Button
          v-if="computers.length < 2"
          type="button"
          size="lg"
          data-try-project
          :disabled="isLoading"
          @click="emit('example')"
        >
          <PanelsTopLeft />
          {{ t('projects.example') }}
        </Button>
        <LoadingButton
          v-else
          data-launch-project
          :aria-label="t('projects.launch', { count: plan.tasks.length })"
          :aria-busy="isLoading"
          type="submit"
          size="lg"
          :loading="isLoading"
          :disabled="!configured || !selectable"
        >
          <Play />
          {{ t('projects.launch', { count: plan.tasks.length }) }}
        </LoadingButton>
      </div>
    </form>
    <PlanProposal
      v-if="planning"
      :draft="plan"
      :computers="computers"
      @close="planning = false"
      @apply="useProposal"
    />
    <AssignmentEditor
      v-if="editing !== null"
      :assignment="editingTask || { bot_id: unassigned[0]?.id ?? '', title: '', instruction: '', filename: '' }"
      :others="others"
      :computers="editingTask?.bot_id ? computers : unassigned"
      :removable="!!editingTask && plan.tasks.length > 2"
      @close="editing = null"
      @save="saveAssignment"
      @remove="removeAssignment"
    />
  </PageShell>
</template>
