<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useNow } from '@vueuse/core'
import type { BotsBot, ProjectsProject, ProjectsTask } from '@memohai/sdk'
import {
  ActionCard, Badge, Button, CalloutBanner, PageShell, PanePlaceholder, SectionGroup, TextButton,
} from '@felinic/ui'
import { Archive, ArchiveRestore, ChevronRight, CopyPlus, FolderDown, Monitor } from 'lucide-vue-next'
import LoadingButton from '@/components/loading-button/index.vue'
import { isActive, stateTone } from '@/utils/project-run'
import { useProject, useProjectActions } from '@/composables/api/useProjects'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { formatDateTimeShort } from '@/utils/date-time'
import { hasBotPermission } from '@/utils/bot-permissions'
import { botLabel } from './plan'
import { useProjectReview } from './useProjectReview'
import ProjectFlow from './project-flow.vue'
import ProjectTimeline from './project-timeline.vue'
import { formatDuration } from './timing'
import ProjectTask from './project-task.vue'
import ProjectFiles from './project-files.vue'

const props = defineProps<{ projectId: string, bots: BotsBot[] }>()
defineEmits<{ history: [], reuse: [project: ProjectsProject] }>()
const { t, locale } = useI18n()
const { data: project, error, isPending, refetch } = useProject(props.projectId)
const { archive, collect, control } = useProjectActions(props.projectId)
const now = useNow({ interval: 1000 })
const tasks = computed(() => project.value?.tasks ?? [])
const completed = computed(() => tasks.value.filter(task => task.state === 'completed').length)
const selected = ref('')
const task = computed(() => tasks.value.find(item => item.filename === selected.value))
const {
  approved, files, collected, unchanged, byName, issues, statuses, receipt, rememberDelivery,
} = useProjectReview(tasks, collect, error)

// Preserve a note across a transient refresh failure. A new run never inherits
// a revision written for its predecessor.
const notes = reactive(new Map<string, string>())
const revision = computed({
  get() {
    const item = task.value
    if (!item) return ''
    const key = item.run_id || item.session_id
    if (key && notes.has(key)) return notes.get(key)!
    const issue = byName.value.get(item.filename)?.error_code
    if (issue === 'workspace_file.not_found') return t('projects.missingRevision', { path: item.path })
    if (issue === 'project.output_invalid') return t('projects.invalidRevision', { path: item.path })
    return ''
  },
  set(value: string) {
    const key = task.value?.run_id || task.value?.session_id
    if (key) notes.set(key, value)
  },
})
const destinations = computed(() => project.value?.archived ? [] : tasks.value.flatMap((item) => {
  const bot = props.bots.find(candidate => candidate.id === item.bot_id)
  return item.session_id && item.bot_id && bot && hasBotPermission(bot.current_user_permissions, 'manage')
    ? [{ sessionId: item.session_id, botId: item.bot_id, name: botLabel(bot) }] : []
}))
const pending = computed(() => archive.isLoading.value || collect.isLoading.value || control.isLoading.value)
const attention = computed(() => tasks.value.find(item => item.state === 'waiting_decision')
  ?? tasks.value.find(item => item.state !== 'completed' && !isActive(item.state)))
const created = computed(() => project.value && formatDateTimeShort(project.value.created_at, { locale: locale.value }))
const longGoal = computed(() => (project.value?.goal.length ?? 0) > 240 || project.value?.goal.includes('\n'))
const expanded = ref(false)

function label(item: ProjectsTask) {
  const bot = props.bots.find(candidate => candidate.id === item.bot_id)
  return bot ? botLabel(bot) : t('projects.computer')
}

function elapsed(item: ProjectsTask) {
  if (!item.started_at) return ''
  const stop = item.finished_at ? Date.parse(item.finished_at) : now.value.getTime()
  return formatDuration(stop - Date.parse(item.started_at))
}

function description(item: ProjectsTask) {
  return [label(item), item.runtime === 'model' ? t('projects.native') : item.runtime, item.filename, item.active_tool || elapsed(item)]
    .filter(Boolean).join(' · ')
}

function inspect(filename: string) {
  control.reset()
  selected.value = filename
}

async function act(action: 'run' | 'stop', revision = '') {
  const current = task.value
  if (!current?.session_id || pending.value || error.value) return
  try {
    await control.mutateAsync({ action, sessionId: current.session_id, runId: current.run_id ?? '', revision })
    notes.delete(current.run_id || current.session_id)
    selected.value = ''
  } catch {
    // Keep the note and the task dialog open. The mutation owns the error.
  }
}
</script>

<template>
  <PanePlaceholder
    v-if="isPending"
    loading
  />
  <PageShell
    v-else
    width="xl"
    :title="project?.title ?? t('projects.title')"
    :description="created"
  >
    <template #actions>
      <Button
        v-if="project && !error"
        size="sm"
        variant="ghost"
        data-reuse-project
        :disabled="pending"
        @click="$emit('reuse', project)"
      >
        <CopyPlus />
        {{ t('projects.reuse') }}
      </Button>
      <LoadingButton
        v-if="project && !error"
        size="sm"
        variant="ghost"
        :aria-label="t(project.archived ? 'projects.restore' : 'projects.archive')"
        :aria-busy="archive.isLoading.value"
        :loading="archive.isLoading.value"
        :disabled="pending && !archive.isLoading.value"
        @click="archive.mutate(!project.archived)"
      >
        <ArchiveRestore v-if="project.archived" />
        <Archive v-else />
        {{ t(project.archived ? 'projects.restore' : 'projects.archive') }}
      </LoadingButton>
    </template>
    <div class="space-y-8">
      <CalloutBanner
        v-if="error"
        tone="destructive"
        :title="resolveApiErrorMessage(error, t('common.loadFailed'))"
        :description="t('projects.stale')"
      >
        <Button
          variant="ghost"
          size="sm"
          @click="$emit('history')"
        >
          {{ t('projects.history') }}
        </Button>
        <Button
          variant="outline"
          size="sm"
          @click="refetch()"
        >
          {{ t('common.retry') }}
        </Button>
      </CalloutBanner>
      <template v-else-if="project">
        <CalloutBanner
          v-if="archive.error.value"
          tone="destructive"
          :description="resolveApiErrorMessage(archive.error.value, t('projects.archiveFailed'))"
        />
        <CalloutBanner
          v-if="project.archived"
          :description="t('projects.archivedHint')"
        />
        <SectionGroup :title="t('projects.goal')">
          <div class="px-2 text-control leading-relaxed">
            <p
              class="whitespace-pre-wrap wrap-anywhere"
              :class="{ 'line-clamp-3': longGoal && !expanded }"
            >
              {{ project.goal }}
            </p>
            <TextButton
              v-if="longGoal"
              :aria-expanded="expanded"
              @click="expanded = !expanded"
            >
              {{ t(expanded ? 'common.collapse' : 'common.expand') }}
            </TextButton>
          </div>
        </SectionGroup>
        <SectionGroup
          :title="t('projects.runs')"
          :description="t('projects.runHint')"
        >
          <template #actions>
            <div class="flex items-center gap-3">
              <ProjectTimeline
                :tasks="tasks"
                :clock="now.getTime()"
                :label="label"
              />
              <span
                class="text-label font-medium tabular-nums"
                role="status"
              >
                {{ t('projects.finished', { count: completed, total: tasks.length }) }}
              </span>
            </div>
          </template>
          <ProjectFlow
            :states="statuses"
            :collected="collected"
          >
            <ActionCard
              v-for="item in tasks"
              :key="item.filename"
              data-project-task
              :data-run-state="item.state"
              :title="item.title"
              :description="description(item)"
              @click="inspect(item.filename)"
            >
              <template #icon>
                <Monitor class="text-accent-purple" />
              </template>
              <template #trailing>
                <Badge
                  v-if="issues.get(item.filename)"
                  variant="warning"
                >
                  {{ t(`projects.${issues.get(item.filename)}`) }}
                </Badge>
                <Badge
                  v-else
                  :variant="stateTone(item.state)"
                >
                  {{ t(`projects.state.${item.stopping ? 'stopping' : item.state}`) }}
                </Badge>
                <ChevronRight class="size-4 shrink-0 text-muted-foreground" />
              </template>
            </ActionCard>
          </ProjectFlow>
        </SectionGroup>
        <CalloutBanner
          v-if="attention"
          tone="warning"
          :title="attention.title"
          :description="t(attention.state === 'waiting_decision' ? 'projects.awaiting'
            : attention.state === 'unavailable' ? 'projects.unavailable' : 'projects.recover')"
        >
          <Button
            size="sm"
            variant="outline"
            @click="inspect(attention.filename)"
          >
            {{ t('projects.inspect') }}
          </Button>
        </CalloutBanner>
        <div class="flex flex-wrap items-center justify-between gap-3">
          <p class="max-w-xl text-body text-muted-foreground">
            {{ t('projects.collectHint') }}
          </p>
          <LoadingButton
            data-collect-project
            :aria-label="t(files.length ? 'projects.recollect' : 'projects.collect')"
            :aria-busy="collect.isLoading.value"
            :variant="files.length ? 'outline' : 'default'"
            :disabled="!completed || (pending && !collect.isLoading.value)"
            :loading="collect.isLoading.value"
            @click="collect.mutate()"
          >
            <FolderDown />
            {{ t(files.length ? 'projects.recollect' : 'projects.collect') }}
          </LoadingButton>
        </div>
        <CalloutBanner
          v-if="collect.error.value"
          tone="destructive"
          :description="resolveApiErrorMessage(collect.error.value, t('projects.readFailed'))"
        />
        <CalloutBanner
          v-if="unchanged.length"
          data-unchanged-output
          tone="warning"
          :description="t('projects.unchanged', { files: unchanged.join(', ') })"
        />
        <ProjectFiles
          v-if="files.length && !collect.error.value"
          :project-id="projectId"
          :destinations="destinations"
          :files="files"
          :receipt="receipt"
          :total="tasks.length"
          :disabled="pending"
          @repair="inspect"
          @approve="approved.add($event)"
          @discard="approved.delete($event)"
          @copied="rememberDelivery"
        />
        <ProjectTask
          v-if="task"
          :key="task.filename"
          v-model:revision="revision"
          :task="task"
          :file-error="byName.get(task.filename)?.error_code"
          :label="label(task)"
          :archived="project.archived"
          :loading="control.isLoading.value"
          :error="control.error.value ? resolveApiErrorMessage(control.error.value, t('projects.taskFailed')) : ''"
          @close="selected = ''"
          @run="act('run', $event)"
          @stop="act('stop')"
        />
      </template>
    </div>
  </PageShell>
</template>
