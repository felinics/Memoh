<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ProjectsTask } from '@memohai/sdk'
import { Dialog, DialogBody, DialogDescription, DialogHeader, DialogPanel, DialogTitle, MetricReadout, TextButton } from '@felinic/ui'
import { Timer } from 'lucide-vue-next'
import { isActive } from '@/utils/project-run'
import { formatDuration, timeline } from './timing'

const props = defineProps<{
  tasks: ProjectsTask[]
  clock: number
  label: (item: ProjectsTask) => string
}>()
const { t } = useI18n()
const open = ref(false)
const stats = computed(() => timeline(props.tasks.flatMap((task) => {
  const active = isActive(task.state)
  if (!task.started_at || (!active && !task.finished_at)) return []
  return [{
    name: props.label(task),
    filename: task.filename,
    start: Date.parse(task.started_at),
    end: task.finished_at ? Date.parse(task.finished_at) : props.clock,
    active,
  }]
})))
</script>

<template>
  <template v-if="stats">
    <TextButton
      data-project-timeline
      @click="open = true"
    >
      <Timer />
      {{ t('projects.timing') }}
    </TextButton>
    <Dialog v-model:open="open">
      <DialogPanel width="2xl">
        <DialogHeader class="pr-6">
          <DialogTitle>{{ t('projects.timing') }}</DialogTitle>
          <DialogDescription>{{ t('projects.timeNotice') }}</DialogDescription>
        </DialogHeader>
        <DialogBody>
          <div class="space-y-6">
            <div class="grid grid-cols-3 gap-3">
              <MetricReadout
                :label="t('projects.peak')"
                :value="String(stats.peak)"
              />
              <MetricReadout
                :label="t('projects.elapsed')"
                :value="formatDuration(stats.elapsed)"
              />
              <MetricReadout
                :label="t('projects.overlap')"
                :value="formatDuration(stats.overlap)"
              />
            </div>
            <ol class="space-y-4">
              <li
                v-for="row in stats.rows"
                :key="row.filename"
                class="space-y-1.5"
              >
                <p class="flex items-center justify-between gap-3 text-body">
                  <span class="min-w-0 truncate">
                    {{ row.name }} · {{ row.filename }}
                  </span>
                  <span class="shrink-0 tabular-nums text-muted-foreground">
                    {{ formatDuration(row.end - row.start) }}
                  </span>
                </p>
                <!-- Offsets and widths share the same time axis across computers. -->
                <div
                  aria-hidden="true"
                  class="relative h-3.5 overflow-hidden rounded-sm bg-muted"
                >
                  <div
                    class="absolute inset-y-0 min-w-px rounded-sm"
                    :class="row.active ? 'bg-accent-blue' : 'bg-accent-purple'"
                    :style="{ left: row.offset + '%', width: row.width + '%' }"
                  />
                </div>
              </li>
            </ol>
          </div>
        </DialogBody>
      </DialogPanel>
    </Dialog>
  </template>
</template>
