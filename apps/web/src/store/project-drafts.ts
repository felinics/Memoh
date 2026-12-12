import { defineStore } from 'pinia'
import { onScopeDispose, ref } from 'vue'
import type { ProjectsPlan } from '@memohai/sdk'
import { onAuthSessionCleared } from '@/lib/auth-session'

export type ProjectPreset = 'web' | 'module' | 'patch' | 'custom'

// User input only. Switching templates or going to create another computer
// must not overwrite a plan. No prompts or file contents go to browser storage.
export const useProjectDrafts = defineStore('project-drafts', () => {
  const lastOpened = ref('')
  const preset = ref<ProjectPreset>('web')
  const plans = ref<Partial<Record<ProjectPreset, ProjectsPlan>>>({})
  onScopeDispose(onAuthSessionCleared(() => {
    lastOpened.value = ''
    preset.value = 'web'
    plans.value = {}
  }))
  return { lastOpened, preset, plans }
})
