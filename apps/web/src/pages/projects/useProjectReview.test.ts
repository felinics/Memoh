import { effectScope, nextTick, ref, shallowRef } from 'vue'
import { describe, expect, it } from 'vitest'
import type { ProjectsOutput, ProjectsTask } from '@memohai/sdk'
import { fileSetKey, hasFile, replyFile, replyKey } from './delivery'
import { useProjectReview } from './useProjectReview'

const task: ProjectsTask = {
  filename: 'a.js', path: '/data/projects/p/a.js', title: 'A', instruction: 'Write',
  state: 'completed', stopping: false, session_id: 'a', run_id: 'first',
}
const file: ProjectsOutput = { filename: 'a.js', run_id: 'first', size: 7, sha256: 'hash', content: 'source\n' }
const result = { bot_id: 'bot', path: '/data/projects/p/review' }

function board() {
  const scope = effectScope()
  const tasks = shallowRef([task])
  const error = ref<Error>()
  const collect = {
    data: shallowRef<ProjectsOutput[]>(),
    error: ref<Error>(),
    isLoading: ref(false),
    reset() {
      collect.data.value = undefined
      collect.error.value = undefined
    },
  }
  const review = scope.run(() => useProjectReview(tasks, collect, error))!
  return { tasks, error, collect, ...review, close: () => scope.stop() }
}

describe('project review lifetime', () => {
  it('requires a fresh choice even if the same reply was collected twice', ({ onTestFinished }) => {
    const view = board()
    onTestFinished(view.close)
    const reply = {
      filename: 'a.js', run_id: 'first', size: 0, error_code: 'workspace_file.not_found',
      reply: { size: 7, sha256: 'hash', content: 'source\n' },
    }
    view.collect.data.value = [reply]
    expect(view.statuses.value).toEqual(['missingFile'])
    view.approved.add(replyKey(replyFile(reply)!))
    expect(view.collected.value).toBe(1)
    view.collect.data.value = [{ ...reply }]
    expect(view.collected.value).toBe(0)
    expect(view.approved.size).toBe(0)
  })

  it('keeps the receipt only for an identical re-read and rejects a late result after retry', async ({ onTestFinished }) => {
    const view = board()
    onTestFinished(view.close)
    view.collect.data.value = [file]
    const key = fileSetKey(view.files.value.filter(hasFile))
    view.rememberDelivery(result, key)
    view.collect.isLoading.value = true
    view.collect.data.value = undefined
    await nextTick()
    expect(view.receipt.value).toBeUndefined()
    view.collect.data.value = [{ ...file }]
    view.collect.isLoading.value = false
    await nextTick()
    expect(view.receipt.value).toEqual(result)

    view.tasks.value = [{ ...task, run_id: 'next', state: 'running' }]
    await nextTick()
    expect(view.collected.value).toBe(0)
    view.tasks.value = [{ ...task, run_id: 'next' }]
    view.collect.data.value = [{ ...file, run_id: 'next' }]
    view.rememberDelivery(result, key)
    expect(view.receipt.value).toBeUndefined()
    expect(view.unchanged.value).toEqual(['a.js'])
    view.collect.data.value = [{ ...file, run_id: 'next', sha256: 'new', content: 'edited\n' }]
    expect(view.unchanged.value).toEqual([])
  })

  it('discards the cached result when a collection fails', async ({ onTestFinished }) => {
    const view = board()
    onTestFinished(view.close)
    view.collect.data.value = [file]
    view.rememberDelivery(result, fileSetKey(view.files.value.filter(hasFile)))
    view.collect.error.value = new Error('read failed')
    await nextTick()
    expect(view.files.value).toEqual([])
    view.collect.data.value = [{ ...file }]
    view.collect.error.value = undefined
    expect(view.receipt.value).toBeUndefined()
  })

  it.each(['error', 'revoked'])('drops readable content across a project refresh (%s)', async (reason) => {
    const view = board()
    try {
      view.collect.data.value = [file]
      if (reason === 'error') view.error.value = new Error('refresh failed')
      else view.tasks.value = [{ ...task, state: 'unavailable', session_id: undefined }]
      await nextTick()
      view.error.value = undefined
      view.tasks.value = [task]
      expect(view.files.value).toEqual([])
      expect(view.collect.data.value).toBeUndefined()
    } finally {
      view.close()
    }
  })
})
