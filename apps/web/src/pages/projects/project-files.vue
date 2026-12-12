<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { createReusableTemplate } from '@vueuse/core'
import { useCompactShell } from '@/composables/useEnvironment'
import { useI18n } from 'vue-i18n'
import type { HandlersAssembledProject, ProjectsOutput } from '@memohai/sdk'
import {
  ActionCard, Button, CalloutBanner, CodePanel, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader,
  DialogPanel, DialogTitle, SectionGroup, toast,
} from '@felinic/ui'
import { Download, FileCode2, FileWarning, FolderInput, FolderCheck, MessageSquareCode, Package, PanelsTopLeft } from 'lucide-vue-next'
import HtmlPreview from '@/components/html-preview/index.vue'
import LoadingButton from '@/components/loading-button/index.vue'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { bundle, download, fileIssue, fileSetKey, hasFile, replyFile, replyKey, type DeliveryDestination } from './delivery'
import ProjectAssembly from './project-assembly.vue'

const compact = useCompactShell()
const [DefineFileActions, ReuseFileActions] = createReusableTemplate()
const props = defineProps<{
  projectId: string
  files: ProjectsOutput[]
  total: number
  disabled: boolean
  receipt?: HandlersAssembledProject
  destinations: DeliveryDestination[]
}>()
const { t } = useI18n()
const emit = defineEmits<{
  repair: [filename: string]
  approve: [key: string]
  discard: [key: string]
  copied: [result: HandlersAssembledProject, key: string]
}>()
const selected = ref('')
const reviewed = computed(() => props.files.filter(hasFile))
const chosen = computed(() => props.files.find(f => f.filename === selected.value))
const suggestion = computed(() => chosen.value && replyFile(chosen.value))
const opened = computed(() => chosen.value && hasFile(chosen.value) ? chosen.value : suggestion.value)

function describe(file: ProjectsOutput) {
  if (hasFile(file)) {
    const info = t('projects.fileInfo', { size: file.size.toLocaleString(), hash: file.sha256.slice(0, 8) })
    return file.reply ? t('projects.fromReply') + ' · ' + info : info
  }
  if (file.reply) return t('projects.reviewReply')
  return fileIssue(file) === 'missingFile' ? t('projects.missingHint')
    : resolveApiErrorMessage({ code: file.error_code }, t('projects.readFailed'))
}

function selectFile(file: ProjectsOutput) {
  if (hasFile(file) || replyFile(file)) selected.value = file.filename
  else emit('repair', file.filename)
}

function chooseReply() {
  const file = opened.value
  if (!file?.reply || props.disabled) return
  if (suggestion.value) emit('approve', replyKey(file))
  else emit('discard', replyKey(file))
  selected.value = ''
}

const packing = ref(false)
const assembly = ref<'copy' | 'receipt'>()
const receiptOwner = computed(() => props.destinations.find(d => d.botId === props.receipt?.bot_id))
const fileKey = computed(() => fileSetKey(reviewed.value))
function rememberDelivery(result: HandlersAssembledProject, key: string) {
  emit('copied', result, key)
}
const receiptLabel = computed(() => {
  const result = props.receipt?.test_result
  if (!result) return props.receipt?.path
  if (result.exit_code == null || result.error_code) return t('projects.checkUnknown')
  return t('projects.checkedTests', { code: result.exit_code, duration: result.duration_ms })
})
const allPresent = computed(() => reviewed.value.length === props.total)
const entry = computed(() => reviewed.value.find(file => /^index\.html?$/i.test(file.filename))
  ?? reviewed.value.find(file => /\.html?$/i.test(file.filename)))
const preview = ref('')
const rendering = ref(false)

watch(fileKey, () => {
  assembly.value = undefined
  preview.value = ''
})

async function previewPage() {
  const page = entry.value
  if (!page || rendering.value) return
  rendering.value = true
  try {
    const { staticPreview } = await import('./static-preview')
    if (entry.value === page && allPresent.value) preview.value = staticPreview(page, reviewed.value)
  } catch {
    toast.error(t('projects.previewFailed'))
  } finally {
    rendering.value = false
  }
}
function downloadFile() {
  const file = opened.value
  if (file && !props.disabled) download(new Blob([file.content], { type: 'text/plain' }), file.filename)
}

async function exportBundle() {
  if (packing.value || props.disabled || !allPresent.value) return
  const snapshot = reviewed.value
  packing.value = true
  try {
    const blob = await bundle(snapshot)
    if (props.disabled || snapshot.some((file, i) => file !== reviewed.value[i])) return
    download(blob, `memoh-${props.projectId.slice(0, 8)}.zip`)
  } catch {
    toast.error(t('projects.packFailed'))
  } finally {
    packing.value = false
  }
}
</script>

<template>
  <DefineFileActions>
    <LoadingButton
      v-if="entry"
      variant="outline"
      data-preview-project
      :aria-label="t('projects.preview')"
      :aria-busy="rendering"
      :loading="rendering"
      :disabled="disabled"
      @click="previewPage"
    >
      <PanelsTopLeft />
      {{ t('projects.preview') }}
    </LoadingButton>
    <Button
      v-if="destinations.length"
      data-project-assemble
      variant="outline"
      :disabled="disabled"
      @click="assembly = 'copy'"
    >
      <FolderInput />
      {{ t('projects.assemble') }}
    </Button>
    <LoadingButton
      data-download-bundle
      :aria-label="t('projects.download')"
      :aria-busy="packing"
      :loading="packing"
      :disabled="disabled"
      @click="exportBundle"
    >
      <Package />
      {{ t('projects.download') }}
    </LoadingButton>
  </DefineFileActions>
  <SectionGroup
    :title="t('projects.deliverables')"
    :description="t(allPresent ? 'projects.reviewHint' : 'projects.partial')"
  >
    <template
      v-if="allPresent && !compact"
      #actions
    >
      <ReuseFileActions />
    </template>
    <div
      v-if="allPresent && compact"
      class="flex flex-wrap gap-2"
    >
      <ReuseFileActions />
    </div>
    <ActionCard
      v-if="receipt && receiptOwner"
      data-delivery-result
      :title="t('projects.lastCopy', { name: receiptOwner.name })"
      :description="receiptLabel"
      @click="assembly = 'receipt'"
    >
      <template #icon>
        <FolderCheck :class="receipt.test_result && receipt.test_result.exit_code !== 0 ? 'text-destructive' : 'text-accent-green'" />
      </template>
    </ActionCard>
    <ProjectAssembly
      v-if="assembly && allPresent"
      :receipt="assembly === 'receipt' ? receipt : undefined"
      :project-id="projectId"
      :files="reviewed"
      :destinations="destinations"
      :disabled="disabled || !allPresent"
      @copied="rememberDelivery"
      @close="assembly = undefined"
    />
    <Dialog
      :open="!!preview && allPresent"
      @update:open="!$event && (preview = '')"
    >
      <DialogPanel
        width="4xl"
        grow
      >
        <DialogHeader class="pr-6">
          <DialogTitle>{{ t('projects.preview') }}</DialogTitle>
          <DialogDescription>{{ t('projects.previewHint') }}</DialogDescription>
        </DialogHeader>
        <HtmlPreview
          v-if="preview"
          :content="preview"
        />
      </DialogPanel>
    </Dialog>
    <div class="@container">
      <div class="grid grid-cols-1 gap-2.5 @xl:grid-cols-2 @3xl:grid-cols-3">
        <ActionCard
          v-for="file in files"
          :key="file.filename"
          data-project-file
          :title="file.filename"
          :description="describe(file)"
          @click="selectFile(file)"
        >
          <template #icon>
            <MessageSquareCode
              v-if="file.reply"
              class="text-accent-purple"
            />
            <FileCode2
              v-else-if="hasFile(file)"
              class="text-accent-green"
            />
            <FileWarning
              v-else
              class="text-destructive"
            />
          </template>
        </ActionCard>
      </div>
    </div>
    <Dialog
      :open="!!opened"
      @update:open="!$event && (selected = '')"
    >
      <DialogPanel
        v-if="opened"
        width="3xl"
        footer
      >
        <DialogHeader class="min-w-0 pr-6">
          <DialogTitle class="wrap-anywhere">
            {{ opened.filename }}
          </DialogTitle>
          <DialogDescription class="font-mono wrap-anywhere">
            SHA-256 · {{ opened.sha256 }}
          </DialogDescription>
        </DialogHeader>
        <DialogBody>
          <CalloutBanner
            v-if="opened.reply"
            class="mb-4"
            :tone="suggestion ? 'warning' : 'neutral'"
            :description="t(suggestion ? 'projects.replyNotice' : 'projects.replyApproved')"
          />
          <CodePanel
            :code="opened.content"
            :copy-label="t('common.copy')"
            :copied-label="t('common.copied')"
            :copy-failed-message="t('common.copyFailed')"
            bordered
          />
        </DialogBody>
        <DialogFooter>
          <Button
            variant="outline"
            @click="emit('repair', opened.filename); selected = ''"
          >
            {{ t('projects.assignment') }}
          </Button>
          <Button
            v-if="opened.reply"
            data-choose-reply
            :variant="suggestion ? 'default' : 'outline'"
            :disabled="disabled"
            @click="chooseReply"
          >
            {{ t(suggestion ? 'projects.acceptReply' : 'projects.discardReply') }}
          </Button>
          <Button
            v-if="!suggestion"
            :disabled="disabled"
            @click="downloadFile"
          >
            <Download />
            {{ t('projects.downloadFile') }}
          </Button>
        </DialogFooter>
      </DialogPanel>
    </Dialog>
  </SectionGroup>
</template>
