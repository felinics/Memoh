<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  ActionCard, Button, CalloutBanner, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader,
  DialogPanel, DialogTitle, Empty, EmptyDescription, EmptyHeader, EmptyTitle, InlineLoadingRow, SegmentedControl,
} from '@felinic/ui'
import { Workflow } from 'lucide-vue-next'
import { useProjectList } from '@/composables/api/useProjects'
import { formatRelativeTime } from '@/utils/date-time'
import { resolveApiErrorMessage } from '@/utils/api-error'

const open = defineModel<boolean>('open', { required: true })
defineEmits<{ select: [id: string] }>()
const { t, locale } = useI18n()
const filter = ref('active')
const cursors = ref<string[]>([])
const options = computed(() => ['active', 'archived'].map(value => ({ value, label: t(`projects.${value}`) })))
watch(filter, () => { cursors.value = [] }, { flush: 'sync' })
const { data, error, isPending, refetch } = useProjectList(() => filter.value === 'archived', () => cursors.value.at(-1) ?? '')
</script>

<template>
  <Dialog v-model:open="open">
    <DialogPanel
      width="xl"
      :footer="!!data?.next || !!cursors.length"
    >
      <DialogHeader>
        <DialogTitle>{{ t('projects.history') }}</DialogTitle>
        <DialogDescription>{{ t('projects.historyHint') }}</DialogDescription>
      </DialogHeader>
      <DialogBody>
        <div class="space-y-4">
          <SegmentedControl
            v-model="filter"
            :aria-label="t('projects.history')"
            :items="options"
          />
          <InlineLoadingRow
            v-if="isPending"
            surface="tab"
          >
            {{ t('common.loading') }}
          </InlineLoadingRow>
          <CalloutBanner
            v-else-if="error"
            tone="destructive"
            :description="resolveApiErrorMessage(error, t('common.loadFailed'))"
          >
            <Button
              size="sm"
              variant="outline"
              @click="refetch()"
            >
              {{ t('common.retry') }}
            </Button>
          </CalloutBanner>
          <div
            v-else-if="data?.items.length"
            class="space-y-2.5"
          >
            <ActionCard
              v-for="item in data.items"
              :key="item.id"
              :title="item.title"
              :description="t('projects.historyRow', { count: item.task_count, time: formatRelativeTime(item.created_at, { locale }) })"
              bordered
              @click="$emit('select', item.id)"
            >
              <template #icon>
                <Workflow />
              </template>
            </ActionCard>
          </div>
          <Empty v-else>
            <EmptyHeader>
              <EmptyTitle>{{ t('projects.empty') }}</EmptyTitle>
              <EmptyDescription>{{ t('projects.emptyHint') }}</EmptyDescription>
            </EmptyHeader>
          </Empty>
        </div>
      </DialogBody>
      <DialogFooter v-if="data?.next || cursors.length">
        <Button
          size="sm"
          variant="ghost"
          :disabled="!cursors.length"
          @click="cursors.pop()"
        >
          {{ t('projects.newer') }}
        </Button>
        <Button
          size="sm"
          variant="outline"
          :disabled="!data?.next"
          @click="data?.next && cursors.push(data.next)"
        >
          {{ t('projects.older') }}
        </Button>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
