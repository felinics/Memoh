<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  Button, CodePanel, Dialog, DialogFooter, DialogHeader, DialogPanel, DialogTitle, DialogDescription,
  Tabs, TabsContent, TabsList, TabsTrigger, toast,
} from '@felinic/ui'
import { Download } from 'lucide-vue-next'
import LoadingButton from '@/components/loading-button/index.vue'
import { bundle, download } from './delivery'
import { pulseExample } from './pulse-example'

const { t, locale } = useI18n()
const emit = defineEmits<{ close: [], use: [] }>()
const sample = computed(() => pulseExample(locale.value))
const packing = ref(false)

async function save() {
  if (packing.value) return
  packing.value = true
  try {
    download(await bundle(sample.value.files), 'pulse.zip')
  } catch {
    toast.error(t('projects.packFailed'))
  } finally {
    packing.value = false
  }
}
</script>

<template>
  <Dialog
    open
    @update:open="!$event && emit('close')"
  >
    <DialogPanel
      width="4xl"
      grow
      footer
    >
      <DialogHeader class="pr-6">
        <DialogTitle>{{ t('projects.templates.web.title') }}</DialogTitle>
        <DialogDescription>{{ t('projects.exampleHint') }}</DialogDescription>
      </DialogHeader>
      <Tabs
        default-value="demo"
        class="min-h-0 min-w-0"
      >
        <TabsList :aria-label="t('projects.example')">
          <TabsTrigger value="demo">
            {{ t('projects.interact') }}
          </TabsTrigger>
          <TabsTrigger
            v-for="file in sample.files"
            :key="file.filename"
            :value="file.filename"
          >
            {{ file.label }}
          </TabsTrigger>
        </TabsList>
        <TabsContent
          value="demo"
          class="min-h-0"
        >
          <iframe
            data-pulse-example
            class="block size-full rounded-lg border-0"
            sandbox="allow-scripts"
            referrerpolicy="no-referrer"
            :title="t('projects.templates.web.title')"
            :srcdoc="sample.document"
          />
        </TabsContent>
        <TabsContent
          v-for="file in sample.files"
          :key="file.filename"
          :value="file.filename"
          class="min-h-0 min-w-0 overflow-auto"
        >
          <CodePanel
            :code="file.content"
            :copy-label="t('common.copy')"
            :copied-label="t('common.copied')"
            :copy-failed-message="t('common.copyFailed')"
            bordered
          />
        </TabsContent>
      </Tabs>
      <DialogFooter>
        <LoadingButton
          data-save-example
          variant="outline"
          :aria-label="t('projects.exampleZip')"
          :loading="packing"
          :aria-busy="packing"
          @click="save"
        >
          <Download />
          {{ t('projects.exampleZip') }}
        </LoadingButton>
        <Button
          data-use-example
          @click="emit('use')"
        >
          {{ t('projects.examplePlan') }}
        </Button>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
