<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { useQuery } from '@pinia/colada'
import { getBotsQuery } from '@memohai/sdk/colada'
import { BackButton, Button, CalloutBanner, PanePlaceholder, toast } from '@felinic/ui'
import { FileUp, History, PanelsTopLeft, Plus } from 'lucide-vue-next'
import { useMacTrafficReserve } from '@/composables/useMacTrafficReserve'
import { usePendingBotsRefresh } from '@/composables/usePendingBotsRefresh'
import { useProjectDrafts } from '@/store/project-drafts'
import { useChatStore } from '@/store/chat-list'
import { resolveApiErrorMessage } from '@/utils/api-error'
import ProjectComposer from './project-composer.vue'
import ProjectBoard from './project-board.vue'
import ProjectHistory from './project-history.vue'
import ProjectTemplateDialog from './project-template.vue'
import { freshPlan, readyComputers } from './plan'
import { readTemplate, templateDraft, toTemplate, type ProjectTemplate } from './template'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const drafts = useProjectDrafts()
const chat = useChatStore()
const macTrafficReserve = useMacTrafficReserve()
const history = ref(false)
const scroll = ref<HTMLElement>()
const fileInput = ref<HTMLInputElement>()
const invalidTemplate = ref(false)
const transfer = ref<{ plan: ProjectTemplate, imported: boolean }>()
const example = shallowRef<typeof import('./project-example.vue')['default']>()
const instance = ref(0)
let mounted = true
onBeforeUnmount(() => { mounted = false })
const id = computed(() => String(route.params.projectId || ''))
const { data, error, isPending, refetch } = useQuery(getBotsQuery())
const bots = computed(() => data.value?.items ?? [])
usePendingBotsRefresh(bots)

async function showExample() {
  try {
    const { default: component } = await import('./project-example.vue')
    if (mounted && !id.value) example.value = component
  } catch {
    toast.error(t('common.loadFailed'))
  }
}

function showExamplePlan() {
  example.value = undefined
  const plan = freshPlan('web', readyComputers(bots.value), t)
  transfer.value = { plan: toTemplate(plan), imported: false }
}

async function openFile() {
  const input = fileInput.value
  const file = input?.files?.[0]
  if (!input || !file) return
  input.value = ''
  invalidTemplate.value = false
  try {
    const plan = await readTemplate(file)
    if (mounted && !id.value) transfer.value = { plan, imported: true }
  } catch {
    if (mounted && !id.value) {
      invalidTemplate.value = true
      scroll.value?.scrollTo({ top: 0 })
    }
  }
}

function applyTemplate() {
  if (!transfer.value) return
  drafts.plans.custom = templateDraft(transfer.value.plan, readyComputers(bots.value))
  drafts.preset = 'custom'
  transfer.value = undefined
  instance.value++
  if (id.value) showProject()
  scroll.value?.scrollTo({ top: 0 })
  toast.success(t('projects.planImported'))
}

watch(id, async (value) => {
  invalidTemplate.value = false
  transfer.value = undefined
  example.value = undefined
  drafts.lastOpened = value
  await nextTick()
  scroll.value?.scrollTo({ top: 0 })
}, { immediate: true })

function showProject(projectId = '') {
  history.value = false
  void router.push({ name: 'projects', params: { projectId } })
}

function backToChat() {
  const botName = chat.bots.find(bot => bot.id === chat.currentBotId)?.name
  void router.push(botName ? { name: 'bot', params: { botName } } : { name: 'home' })
}
</script>

<template>
  <div
    data-projects
    class="flex h-dvh min-w-0 flex-col bg-background text-foreground"
  >
    <nav
      class="flex min-h-12 shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border-soft py-1.5 pr-4 [-webkit-app-region:drag]"
      :class="macTrafficReserve ? 'pl-22' : 'pl-2'"
      :aria-label="t('projects.title')"
    >
      <div class="min-w-0 [-webkit-app-region:no-drag]">
        <BackButton
          :label="t('sidebar.chat')"
          @click="backToChat"
        />
      </div>
      <div class="flex items-center gap-2 [-webkit-app-region:no-drag]">
        <template v-if="!id">
          <Button
            variant="ghost"
            size="sm"
            data-project-example
            :aria-label="t('projects.example')"
            @click="showExample"
          >
            <PanelsTopLeft />
            <span class="max-sm:sr-only">{{ t('projects.example') }}</span>
          </Button>
          <input
            ref="fileInput"
            class="hidden"
            type="file"
            accept=".json,application/json"
            @change="openFile"
          >
          <Button
            variant="ghost"
            size="sm"
            data-import-project
            :aria-label="t('projects.import')"
            @click="fileInput?.click()"
          >
            <FileUp />
            <span class="max-sm:sr-only">{{ t('projects.import') }}</span>
          </Button>
        </template>
        <Button
          variant="ghost"
          size="sm"
          data-project-history
          :aria-label="t('projects.history')"
          @click="history = true"
        >
          <History />
          <span class="max-sm:sr-only">{{ t('projects.history') }}</span>
        </Button>
        <Button
          v-if="id"
          variant="outline"
          size="sm"
          data-new-project
          @click="showProject()"
        >
          <Plus />
          {{ t('projects.new') }}
        </Button>
      </div>
    </nav>

    <main
      ref="scroll"
      class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable_both-edges]"
    >
      <div
        v-if="invalidTemplate"
        class="mx-auto max-w-3xl px-4 pt-4"
      >
        <CalloutBanner
          tone="destructive"
          data-import-failed
          :description="t('projects.badTemplate')"
          :dismiss-label="t('projects.dismiss')"
          @dismiss="invalidTemplate = false"
        >
          <Button
            variant="outline"
            size="sm"
            @click="fileInput?.click()"
          >
            {{ t('common.retry') }}
          </Button>
        </CalloutBanner>
      </div>
      <ProjectBoard
        v-if="id"
        :key="id"
        :project-id="id"
        :bots="bots"
        @history="history = true"
        @reuse="project => transfer = { plan: toTemplate(project), imported: false }"
      />
      <PanePlaceholder
        v-else-if="isPending"
        loading
      />
      <div
        v-else-if="error"
        class="mx-auto max-w-3xl p-6"
      >
        <CalloutBanner
          tone="destructive"
          :description="resolveApiErrorMessage(error, t('common.loadFailed'))"
        >
          <Button
            variant="outline"
            size="sm"
            @click="refetch()"
          >
            {{ t('common.retry') }}
          </Button>
        </CalloutBanner>
      </div>
      <ProjectComposer
        v-else
        :key="instance"
        :bots="bots"
        @example="showExample"
        @created="showProject"
      />
    </main>
    <component
      :is="example"
      v-if="example"
      @close="example = undefined"
      @use="showExamplePlan"
    />
    <ProjectTemplateDialog
      v-if="transfer"
      :template="transfer.plan"
      :imported="transfer.imported"
      :overwrite="!!drafts.plans.custom"
      @close="transfer = undefined"
      @apply="applyTemplate"
    />
    <ProjectHistory
      v-if="history"
      v-model:open="history"
      @select="showProject"
    />
  </div>
</template>
