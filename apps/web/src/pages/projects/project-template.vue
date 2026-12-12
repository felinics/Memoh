<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import {
  Button, CalloutBanner, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogTitle, SectionGroup,
} from '@felinic/ui'
import { Download } from 'lucide-vue-next'
import { download } from './delivery'
import type { ProjectTemplate } from './template'

const props = defineProps<{
  template: ProjectTemplate
  imported: boolean
  overwrite: boolean
}>()
const emit = defineEmits<{ close: [], apply: [] }>()
const { t } = useI18n()

function exportTemplate() {
  const json = JSON.stringify(props.template, null, 2) + '\n'
  download(new Blob([json], { type: 'application/json' }), 'memoh-project.json')
}
</script>

<template>
  <Dialog
    open
    @update:open="!$event && emit('close')"
  >
    <DialogPanel
      width="2xl"
      footer
    >
      <DialogHeader class="pr-6">
        <DialogTitle>{{ t(imported ? 'projects.import' : 'projects.reuse') }}</DialogTitle>
        <DialogDescription>{{ t('projects.templateNotice') }}</DialogDescription>
      </DialogHeader>
      <DialogBody>
        <div class="space-y-5">
          <CalloutBanner :description="t(imported ? 'projects.reviewImported' : 'projects.shareNotice')" />
          <SectionGroup :title="template.title">
            <p class="whitespace-pre-wrap text-control wrap-anywhere">
              {{ template.goal }}
            </p>
          </SectionGroup>
          <SectionGroup :title="t('projects.division')">
            <ol class="space-y-4">
              <li
                v-for="item in template.tasks"
                :key="item.filename"
                class="space-y-1 text-body wrap-anywhere"
              >
                <p class="font-medium">
                  {{ item.title }} · <code>{{ item.filename }}</code>
                </p>
                <p class="whitespace-pre-wrap text-muted-foreground">
                  {{ item.instruction }}
                </p>
              </li>
            </ol>
          </SectionGroup>
          <p
            v-if="overwrite"
            class="text-body text-muted-foreground"
          >
            {{ t('projects.overwrite') }}
          </p>
        </div>
      </DialogBody>
      <DialogFooter>
        <Button
          v-if="!imported"
          data-export-project
          variant="outline"
          @click="exportTemplate"
        >
          <Download />
          {{ t('projects.saveTemplate') }}
        </Button>
        <Button
          data-apply-template
          @click="emit('apply')"
        >
          {{ t(overwrite ? 'projects.replaceDraft' : 'projects.useDraft') }}
        </Button>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
