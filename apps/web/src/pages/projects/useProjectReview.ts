import { computed, reactive, shallowRef, watch, type Ref } from 'vue'
import type { HandlersAssembledProject, ProjectsOutput, ProjectsTask } from '@memohai/sdk'
import { currentOutputs, fileIssue, fileSetKey, hasFile, recordCollection, type ReviewMark } from './delivery'

interface Collection {
  data: Readonly<Ref<ProjectsOutput[] | undefined>>
  error: Readonly<Ref<unknown>>
  isLoading: Readonly<Ref<boolean>>
  reset: () => void
}

// A suggested reply needs explicit approval on every collection. Keep
// comparison hashes and a matching receipt only on the current board.
export function useProjectReview(tasks: Readonly<Ref<ProjectsTask[]>>, collect: Collection, error: Readonly<Ref<unknown>>) {
  const approved = reactive(new Set<string>())
  const marks = reactive(new Map<string, ReviewMark>())
  const lastDelivery = shallowRef<{ key: string, result: HandlersAssembledProject }>()

  watch([collect.data, collect.error], ([outputs, failure]) => {
    approved.clear()
    if (failure) lastDelivery.value = undefined
    else if (outputs) recordCollection(marks, outputs)
  }, { flush: 'sync' })

  // A failed refresh or a revoked session can invalidate previously read
  // content. Reset the mutation so a late response cannot restore it.
  watch([error, tasks], ([failure, current], [, previous]) => {
    const sessions = new Set(current.map(task => task.session_id))
    const lostAccess = previous.some(task => task.session_id && !sessions.has(task.session_id))
    if (!failure && !lostAccess) return
    collect.reset()
    lastDelivery.value = undefined
    marks.clear()
  })

  const files = computed(() => currentOutputs(tasks.value, collect.error.value ? [] : collect.data.value ?? [], approved))
  const reviewed = computed(() => files.value.filter(hasFile))
  const collected = computed(() => reviewed.value.length)
  const fileKey = computed(() => fileSetKey(reviewed.value))
  const receipt = computed(() => lastDelivery.value?.key === fileKey.value ? lastDelivery.value.result : undefined)

  // Colada clears mutation data during a re-read. Only reattach the result
  // after the entire reviewed file set, including run and source, matches.
  watch([fileKey, collect.isLoading], ([key, loading]) => {
    if (!loading && lastDelivery.value?.key !== key) lastDelivery.value = undefined
  })
  function rememberDelivery(result: HandlersAssembledProject, key: string) {
    if (fileKey.value === key) lastDelivery.value = { key, result }
  }

  const unchanged = computed(() => reviewed.value.filter(file => marks.get(file.filename)?.unchanged).map(file => file.filename))
  const byName = computed(() => new Map(files.value.map(file => [file.filename, file])))
  const issues = computed(() => new Map(files.value.map(file => [file.filename, fileIssue(file)])))
  const statuses = computed(() => tasks.value.map(item => issues.value.get(item.filename) || item.state))

  return { approved, files, collected, unchanged, byName, issues, statuses, receipt, rememberDelivery }
}
