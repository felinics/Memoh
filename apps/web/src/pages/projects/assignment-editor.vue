<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useForm } from 'vee-validate'
import { toTypedSchema } from '@vee-validate/zod'
import { z } from 'zod'
import {
  Button, CalloutBanner, Dialog, DialogBody, DialogDescription, DialogFooter, DialogHeader, DialogPanel, DialogTitle,
  FieldStack, FormControl, FormField, FormStack, Input, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, Textarea,
} from '@felinic/ui'
import type { ProjectsAssignment } from '@memohai/sdk'
import { useBotAgentsQuery } from '@/composables/api/useBotAgents'
import { resolveApiErrorMessage } from '@/utils/api-error'
import { botLabel, type Computer, validOutputName } from './plan'

const props = defineProps<{
  assignment: ProjectsAssignment
  others: ProjectsAssignment[]
  computers: Computer[]
  removable: boolean
}>()
const emit = defineEmits<{ close: [], save: [task: ProjectsAssignment], remove: [] }>()
const { t } = useI18n()
const schema = computed(() => toTypedSchema(z.object({
  bot_id: z.string().refine(id => props.computers.some(bot => bot.id === id), t('projects.pickComputer')),
  bot_agent_id: z.string(),
  title: z.string().trim().min(1, t('projects.required')).max(80),
  instruction: z.string().trim().min(1, t('projects.required')).max(4000),
  filename: z.string().trim()
    .refine(validOutputName, t('projects.badFile'))
    .refine(name => !props.others.some(item => item.filename.toLowerCase() === name.toLowerCase()), t('projects.duplicateFile')),
})))
const { values, handleSubmit, setFieldValue } = useForm({
  validationSchema: schema,
  initialValues: { ...props.assignment, bot_agent_id: props.assignment.bot_agent_id || 'native' },
})
const botId = computed(() => values.bot_id || '')
const swap = computed(() => props.others.find(item => item.bot_id === botId.value))
const { data, error, refetch } = useBotAgentsQuery(botId)
const agents = computed(() => data.value?.items?.filter(agent => agent.enabled && agent.id) ?? [])

function chooseComputer(value: unknown) {
  if (typeof value !== 'string' || !value || value === botId.value) return
  setFieldValue('bot_id', value)
  const current = [props.assignment, ...props.others].find(item => item.bot_id === value)
  setFieldValue('bot_agent_id', current?.bot_agent_id || 'native')
}

const save = handleSubmit(({ bot_agent_id, ...fields }) => {
  emit('save', bot_agent_id === 'native' ? fields : { ...fields, bot_agent_id })
})
</script>

<template>
  <Dialog
    open
    @update:open="!$event && emit('close')"
  >
    <DialogPanel
      width="lg"
      footer
    >
      <DialogHeader class="pr-6">
        <DialogTitle>{{ t('projects.assignment') }}</DialogTitle>
        <DialogDescription>{{ t('projects.assignmentHint') }}</DialogDescription>
      </DialogHeader>
      <DialogBody>
        <form
          id="project-assignment"
          novalidate
          @submit="save"
        >
          <FormStack>
            <FormField
              v-slot="{ value }"
              name="bot_id"
            >
              <FieldStack
                :label="t('projects.computer')"
                :help="swap ? t('projects.swap', { name: swap.title }) : undefined"
              >
                <Select
                  :model-value="value || undefined"
                  @update:model-value="chooseComputer"
                >
                  <FormControl>
                    <SelectTrigger class="w-full">
                      <SelectValue :placeholder="t('projects.pickComputer')" />
                    </SelectTrigger>
                  </FormControl>
                  <SelectContent>
                    <SelectItem
                      v-for="bot in computers"
                      :key="bot.id"
                      :value="bot.id"
                    >
                      {{ botLabel(bot) }}
                    </SelectItem>
                  </SelectContent>
                </Select>
              </FieldStack>
            </FormField>
            <FormField
              v-slot="{ value, handleChange }"
              name="bot_agent_id"
            >
              <FieldStack :label="t('projects.agent')">
                <Select
                  :model-value="value"
                  @update:model-value="value => value && handleChange(value)"
                >
                  <FormControl>
                    <SelectTrigger class="w-full">
                      <SelectValue />
                    </SelectTrigger>
                  </FormControl>
                  <SelectContent>
                    <SelectItem value="native">
                      {{ t('projects.native') }}
                    </SelectItem>
                    <SelectItem
                      v-for="agent in agents"
                      :key="agent.id"
                      :value="agent.id!"
                    >
                      {{ agent.name }}
                    </SelectItem>
                  </SelectContent>
                </Select>
              </FieldStack>
            </FormField>
            <CalloutBanner
              v-if="error"
              tone="warning"
              :description="resolveApiErrorMessage(error, t('common.loadFailed'))"
            >
              <Button
                type="button"
                variant="outline"
                size="sm"
                @click="refetch()"
              >
                {{ t('common.retry') }}
              </Button>
            </CalloutBanner>
            <FormField
              v-slot="{ componentField }"
              name="title"
              :validate-on-blur="false"
            >
              <FieldStack :label="t('projects.taskTitle')">
                <FormControl>
                  <Input
                    v-bind="componentField"
                    maxlength="80"
                    :placeholder="t('projects.taskPlaceholder')"
                  />
                </FormControl>
              </FieldStack>
            </FormField>
            <FormField
              v-slot="{ componentField }"
              name="instruction"
              :validate-on-blur="false"
            >
              <FieldStack :label="t('projects.instruction')">
                <FormControl>
                  <Textarea
                    v-bind="componentField"
                    class="max-h-40"
                    maxlength="4000"
                    :placeholder="t('projects.instructionPlaceholder')"
                  />
                </FormControl>
              </FieldStack>
            </FormField>
            <FormField
              v-slot="{ componentField }"
              name="filename"
              :validate-on-blur="false"
            >
              <FieldStack
                :label="t('projects.filename')"
                :help="t('projects.fileHint')"
              >
                <FormControl>
                  <Input
                    v-bind="componentField"
                    maxlength="80"
                    placeholder="index.html"
                    spellcheck="false"
                  />
                </FormControl>
              </FieldStack>
            </FormField>
          </FormStack>
        </form>
      </DialogBody>
      <DialogFooter class="sm:justify-between">
        <Button
          v-if="removable"
          variant="ghost"
          @click="emit('remove')"
        >
          {{ t('projects.remove') }}
        </Button>
        <div class="flex flex-wrap justify-end gap-2 sm:ml-auto">
          <Button
            variant="outline"
            @click="emit('close')"
          >
            {{ t('common.cancel') }}
          </Button>
          <Button
            type="submit"
            form="project-assignment"
          >
            {{ t('common.save') }}
          </Button>
        </div>
      </DialogFooter>
    </DialogPanel>
  </Dialog>
</template>
