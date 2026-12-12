<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import {
  Button, CalloutBanner, Checkbox, CodePanel, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogTitle,
  FieldStack, Label, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, toast,
} from '@felinic/ui'
import LoadingButton from '@/components/loading-button/index.vue'
import { useProjectAssembly } from '@/composables/api/useProjects'
import { useWorkdirsStore } from '@/store/workdirs'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { sessionAttentionPath } from '@/utils/session-attention'
import type { HandlersAssembledProject } from '@memohai/sdk'
import { fileSetKey, supportsNodeTests, type ReviewedFile, type DeliveryDestination } from './delivery'
import ProjectTestResult from './project-test-result.vue'

const props = defineProps<{
  projectId: string
  files: ReviewedFile[]
  destinations: DeliveryDestination[]
  disabled: boolean
  receipt?: HandlersAssembledProject
}>()
const emit = defineEmits<{ close: [], copied: [result: HandlersAssembledProject, key: string] }>()
const { t } = useI18n()
const router = useRouter()
const workdirs = useWorkdirsStore()
const { data: response, mutateAsync, isLoading, error } = useProjectAssembly(props.projectId)
const data = computed(() => props.receipt ?? response.value)
const target = ref('')
const destination = computed(() => props.destinations.find(option => option.sessionId === target.value))
const savedName = computed(() => props.destinations.find(option => option.botId === data.value?.bot_id)?.name ?? t('projects.computer'))

const canTest = computed(() => supportsNodeTests(props.files))
const runTests = ref(false)
const copyAction = computed(() => t(runTests.value ? 'projects.copyRun' : 'projects.copy'))

// A confirmation always refers to one destination and one reviewed snapshot.
watch([target, () => fileSetKey(props.files)], () => {
  runTests.value = false
}, { flush: 'sync' })

async function assemble() {
  if (data.value || !destination.value || props.disabled || isLoading.value) return
  const key = fileSetKey(props.files)
  try {
    const result = await mutateAsync({
      target_session_id: target.value,
      ...(runTests.value && canTest.value && { run_node_tests: true }),
      files: props.files.map(({ filename, run_id, sha256, reply }) => ({
        filename, run_id, sha256, ...(reply && { use_reply: true }),
      })),
    })
    emit('copied', result, key)
    if (result.workdir_id) {
      void workdirs.refreshWorkdirs(result.bot_id)
        .catch(reason => toast.error(resolveApiErrorMessage(reason, t('common.loadFailed'))))
    }
  } catch {
    // Show the error next to the selected destination. Never resend writes automatically.
  }
}
</script>

<template>
  <Dialog
    open
    @update:open="!$event && !isLoading && emit('close')"
  >
    <DialogPanel
      width="xl"
      footer
      :show-close-button="!isLoading"
    >
      <DialogHeader class="pr-6">
        <DialogTitle>{{ t(data ? 'projects.copied' : 'projects.assemble') }}</DialogTitle>
        <DialogDescription>
          {{ data ? t('projects.savedAt', { name: savedName }) : t('projects.copyNotice') }}
        </DialogDescription>
      </DialogHeader>
      <DialogBody>
        <div class="space-y-4">
          <template v-if="data">
            <CodePanel
              :code="data.path"
              :copy-label="t('common.copy')"
              :copied-label="t('common.copied')"
              :copy-failed-message="t('common.copyFailed')"
              bordered
              wrap
            />
            <ProjectTestResult
              v-if="data.test_result"
              :result="data.test_result"
            />
            <CalloutBanner
              v-if="data.setup_error_code"
              tone="warning"
              :title="t('projects.registrationFailed')"
              :description="resolveApiErrorMessage({ code: data.setup_error_code }, t('common.loadFailed'))"
            />
          </template>
          <template v-else>
            <FieldStack :label="t('projects.destination')">
              <Select
                v-model="target"
                :disabled="isLoading"
              >
                <SelectTrigger
                  class="w-full"
                  :aria-label="t('projects.destination')"
                >
                  <SelectValue :placeholder="t('projects.pickComputer')" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem
                    v-for="option in destinations"
                    :key="option.sessionId"
                    :value="option.sessionId"
                  >
                    {{ option.name }}
                  </SelectItem>
                </SelectContent>
              </Select>
            </FieldStack>
            <ul class="space-y-1.5 font-mono text-body">
              <li
                v-for="file in files"
                :key="file.filename"
                class="flex justify-between gap-3"
              >
                <span class="truncate">
                  {{ file.filename }}{{ file.reply ? ' · ' + t('projects.fromReply') : '' }}
                </span>
                <span class="text-muted-foreground">{{ file.sha256.slice(0, 12) }}</span>
              </li>
            </ul>
            <div
              v-if="canTest && destination"
              class="space-y-2"
            >
              <div class="flex items-start gap-2">
                <Checkbox
                  id="project-node-check"
                  data-project-run-tests
                  :disabled="disabled || isLoading"
                  :model-value="runTests"
                  @update:model-value="runTests = $event === true"
                />
                <Label
                  for="project-node-check"
                  class="text-body font-normal"
                >
                  {{ t('projects.runConsent', { name: destination.name }) }}
                </Label>
              </div>
              <code class="block text-caption text-muted-foreground wrap-anywhere">node --test index.test.mjs</code>
              <CalloutBanner
                v-if="runTests"
                tone="warning"
                :description="t('projects.runWarning')"
              />
            </div>
            <CalloutBanner
              v-if="error"
              tone="destructive"
              :description="resolveApiErrorMessage(error, t('projects.copyFailed'))"
            />
          </template>
        </div>
      </DialogBody>
      <DialogFooter>
        <Button
          variant="outline"
          :disabled="isLoading"
          @click="emit('close')"
        >
          {{ t(data ? 'common.back' : 'common.cancel') }}
        </Button>
        <Button
          v-if="data?.session_id"
          data-open-review
          @click="router.push(sessionAttentionPath(data.bot_id, data.session_id))"
        >
          {{ t('projects.reviewChat') }}
        </Button>
        <LoadingButton
          v-else-if="!data"
          data-assemble-confirm
          :aria-label="copyAction"
          :aria-busy="isLoading"
          :disabled="disabled || !destination"
          :loading="isLoading"
          @click="assemble"
        >
          {{ copyAction }}
        </LoadingButton>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
