<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import type { ProjectsTask } from '@memohai/sdk'
import {
  Badge, Button, CalloutBanner, CodePanel, Dialog, DialogBody, DialogDescription,
  DialogFooter, DialogHeader, DialogPanel, DialogTitle, FieldStack, Textarea,
} from '@felinic/ui'
import { MessageSquare, RotateCcw, Square } from 'lucide-vue-next'
import LoadingButton from '@/components/loading-button/index.vue'
import { isActive, stateTone } from '@/utils/project-run'
import { sessionAttentionPath } from '@/utils/session-attention'
import { resolveApiErrorMessage } from '@/utils/api-error'

const props = defineProps<{
  task: ProjectsTask
  label: string
  archived: boolean
  loading: boolean
  error: string
  fileError?: string
}>()
const emit = defineEmits<{ close: [], run: [revision: string], stop: [] }>()
const { t } = useI18n()
const router = useRouter()
const revision = defineModel<string>('revision', { required: true })
const active = computed(() => isActive(props.task.state))
const finished = computed(() => props.task.state === 'completed')
const canRun = computed(() => !props.archived && !!props.task.session_id && !active.value)

function openChat() {
  const { bot_id, session_id } = props.task
  if (bot_id && session_id) void router.push(sessionAttentionPath(bot_id, session_id))
}
</script>

<template>
  <Dialog
    open
    @update:open="!$event && !loading && emit('close')"
  >
    <DialogPanel
      width="xl"
      footer
    >
      <DialogHeader class="pr-6">
        <DialogTitle class="break-words">
          {{ task.title }}
        </DialogTitle>
        <DialogDescription>{{ label }}</DialogDescription>
      </DialogHeader>
      <DialogBody>
        <div class="space-y-4">
          <Badge :variant="stateTone(task.state)">
            {{ t(`projects.state.${task.stopping ? 'stopping' : task.state}`) }}
          </Badge>
          <p class="whitespace-pre-wrap text-control wrap-anywhere">
            {{ task.instruction }}
          </p>
          <CodePanel
            :code="task.path"
            :copy-label="t('common.copy')"
            :copied-label="t('common.copied')"
            :copy-failed-message="t('common.copyFailed')"
            bordered
            wrap
          />
          <CalloutBanner
            v-if="task.error_code || task.state === 'unavailable' || task.state === 'waiting_decision'"
            :tone="task.error_code ? 'destructive' : 'warning'"
            :description="task.error_code
              ? resolveApiErrorMessage({ code: task.error_code }, t('projects.taskFailed'))
              : t(task.state === 'waiting_decision' ? 'projects.awaiting' : 'projects.unavailable')"
          />
          <CalloutBanner
            v-if="fileError"
            tone="warning"
            :description="fileError === 'workspace_file.not_found'
              ? t('projects.missingFile')
              : resolveApiErrorMessage({ code: fileError }, t('projects.readFailed'))"
          />
          <FieldStack
            v-if="canRun"
            for="project-revision"
            :label="t(finished ? 'projects.revision' : 'projects.retryNote')"
            :help="t('projects.retryCost')"
          >
            <Textarea
              id="project-revision"
              v-model="revision"
              class="max-h-40"
              :disabled="loading"
              maxlength="4000"
              :placeholder="t('projects.revisionHint')"
            />
          </FieldStack>
          <CalloutBanner
            v-if="error"
            tone="destructive"
            :description="error"
          />
        </div>
      </DialogBody>
      <DialogFooter>
        <Button
          v-if="task.session_id"
          data-project-chat
          :variant="task.state === 'waiting_decision' ? 'default' : 'outline'"
          :disabled="loading"
          @click="openChat"
        >
          <MessageSquare />
          {{ t(task.state === 'waiting_decision' ? 'projects.decide' : 'projects.chat') }}
        </Button>
        <Button
          v-else
          variant="outline"
          @click="emit('close')"
        >
          {{ t('common.back') }}
        </Button>
        <LoadingButton
          v-if="active"
          data-stop-task
          :aria-label="t('projects.stop')"
          :aria-busy="loading"
          variant="outline"
          :loading="loading"
          :disabled="task.stopping || task.state === 'finishing'"
          @click="emit('stop')"
        >
          <Square />
          {{ t('projects.stop') }}
        </LoadingButton>
        <LoadingButton
          v-else-if="canRun"
          data-run-task
          :aria-label="t(finished ? 'projects.revise' : task.state === 'ready' ? 'projects.startTask' : 'projects.retry')"
          :aria-busy="loading"
          :loading="loading"
          :disabled="finished && !revision.trim()"
          @click="emit('run', revision.trim())"
        >
          <RotateCcw />
          {{ t(finished ? 'projects.revise' : task.state === 'ready' ? 'projects.startTask' : 'projects.retry') }}
        </LoadingButton>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
