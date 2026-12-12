<script setup lang="ts">
import type { HandlersProjectTestResult } from '@memohai/sdk'
import { Badge, CalloutBanner, CodePanel } from '@felinic/ui'
import { useI18n } from 'vue-i18n'
import { resolveApiErrorMessage } from '@/utils/api-error'

defineProps<{ result: HandlersProjectTestResult }>()
const { t } = useI18n()
</script>

<template>
  <div
    data-project-test-result
    class="min-w-0 space-y-2"
  >
    <CalloutBanner
      v-if="result.error_code || result.exit_code == null"
      tone="warning"
      :title="t('projects.checkUnknown')"
      :description="result.error_code ? resolveApiErrorMessage({ code: result.error_code }, t('common.loadFailed')) : undefined"
    />
    <Badge
      v-else
      role="status"
      :variant="result.exit_code === 0 ? 'success' : 'destructive'"
    >
      {{ t('projects.checkedTests', { code: result.exit_code, duration: result.duration_ms }) }}
    </Badge>
    <CodePanel
      :code="[result.command, result.output].join('\n')"
      :copy-label="t('common.copy')"
      :copied-label="t('common.copied')"
      :copy-failed-message="t('common.copyFailed')"
      bordered
      wrap
    />
    <p
      v-if="result.truncated"
      class="text-caption text-muted-foreground"
    >
      {{ t('projects.trimmedLog') }}
    </p>
  </div>
</template>
