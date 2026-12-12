<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  Button, CalloutBanner, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogTitle,
  FieldStack, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, SurfaceCard,
} from '@felinic/ui'
import type { ProjectsPlan, ProjectsProposal } from '@memohai/sdk'
import LoadingButton from '@/components/loading-button/index.vue'
import { usePlanProposal } from '@/composables/api/useProjects'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { botLabel, type Computer } from './plan'

const props = defineProps<{ draft: ProjectsPlan, computers: Computer[] }>()
const emit = defineEmits<{ close: [], apply: [proposal: ProjectsProposal] }>()
const { t } = useI18n()
const planner = ref(props.draft.tasks[0]?.bot_id ?? '')
const { data, error, isLoading, mutate } = usePlanProposal()
const available = computed(() => props.computers.some(bot => bot.id === planner.value))

function propose() {
  if (isLoading.value || !available.value) return
  mutate({ bot_id: planner.value, count: props.draft.tasks.length, goal: props.draft.goal })
}
</script>

<template>
  <Dialog
    open
    @update:open="!$event && emit('close')"
  >
    <DialogPanel
      width="xl"
      footer
    >
      <DialogHeader class="pr-6">
        <DialogTitle>{{ t('projects.plan') }}</DialogTitle>
        <DialogDescription>
          {{ t(data ? 'projects.proposalReview' : 'projects.planCost', { count: draft.tasks.length }) }}
        </DialogDescription>
      </DialogHeader>
      <DialogBody>
        <div class="space-y-4">
          <template v-if="data">
            <SurfaceCard
              v-for="(item, index) in data.tasks"
              :key="item.filename"
              padding="row"
              bordered
            >
              <h3 class="text-control font-medium wrap-anywhere">
                {{ item.title }}
              </h3>
              <p class="mt-1 text-body text-muted-foreground wrap-anywhere">
                {{ computers.find(bot => bot.id === draft.tasks[index]?.bot_id)?.display_name }} · {{ item.filename }}
              </p>
              <p class="mt-2 text-label leading-relaxed whitespace-pre-wrap wrap-anywhere">
                {{ item.instruction }}
              </p>
            </SurfaceCard>
          </template>
          <template v-else>
            <p class="max-h-48 overflow-auto whitespace-pre-wrap text-control leading-relaxed wrap-anywhere">
              {{ draft.goal }}
            </p>
            <FieldStack :label="t('projects.planner')">
              <Select
                v-model="planner"
                :disabled="isLoading"
              >
                <SelectTrigger
                  class="w-full"
                  :aria-label="t('projects.planner')"
                >
                  <SelectValue :placeholder="t('projects.pickComputer')" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem
                    v-for="computer in computers"
                    :key="computer.id"
                    :value="computer.id"
                  >
                    {{ botLabel(computer) }}
                  </SelectItem>
                </SelectContent>
              </Select>
            </FieldStack>
          </template>
          <CalloutBanner
            v-if="error"
            tone="destructive"
            :description="resolveApiErrorMessage(error, t('errors.project.plan_failed'))"
          />
        </div>
      </DialogBody>
      <DialogFooter>
        <Button
          variant="outline"
          @click="emit('close')"
        >
          {{ t('common.cancel') }}
        </Button>
        <Button
          v-if="data"
          data-use-proposal
          @click="emit('apply', data)"
        >
          {{ t('projects.apply') }}
        </Button>
        <LoadingButton
          v-else
          data-generate-plan
          :aria-label="t('projects.suggest')"
          :aria-busy="isLoading"
          :loading="isLoading"
          :disabled="!available"
          @click="propose"
        >
          {{ t('projects.suggest') }}
        </LoadingButton>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
